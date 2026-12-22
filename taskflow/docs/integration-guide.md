# Integration Guide

How to embed the orchestrator in your own Go service.

> Prerequisite: read [`architecture.md`](architecture.md) first. This guide assumes you understand the Parent / Task / Step layering and the `TaskRecord` shape.

---

## What you're building

To run the orchestrator, you provide concrete implementations of four dependencies and one callback:

| Dependency        | Interface                            | What it does                                                   |
|-------------------|--------------------------------------|----------------------------------------------------------------|
| Task store        | `store.TaskStore`                    | Persists `TaskRecord`s                                         |
| Artifacts         | `*artifact.Set`                      | Task / step / workflow / render-config definitions, per manifest version |
| Plugin registry   | `*plugins.Registry` (concrete)       | Maps `TaskType` → plugin handler                               |
| Temporal manager  | `engine.TemporalManager`             | Starts task workflows and resumes parked activities            |
| Renderer          | `renderer.Renderer`                  | Turns `(state, data)` + render config → a UI view              |
| Callback          | `orchestrator.TaskCompletedCallback` | Wakes the parent workflow when a task finishes                 |

Then you call:

```go
tm := orchestrator.NewTaskManager(db, artifacts, pluginsReg, nil /* extensions */, taskWorkflowManager, onTaskCompleted, rdr)
```

…and wire `tm.StartTask`, `tm.StartTaskStep`, and `tm.HandleTaskCompletion` into your Temporal handlers. Start every parent workflow with `workflow.VarManifestVersion` set to `artifacts.Current()`: `StartTask` records that version on the task and refuses a payload without one, and every later step, submission and render of the task resolves through it. `demo/main.go` is the complete worked example.

---

## 1. Implementing `TaskStore`

The store is taskflow's persistence port: you provide one to `NewTaskManager` (the gorm store in `store/gorm`, or your own), and only `TaskManager` calls it. Your own code reads and acts on tasks through `TaskManager`, never through the store: the store's writes are guarded steps of the manager's protocol, and its reads expose fields the manager keeps internal.

```go
type TaskStore interface {
    InitTask(ctx context.Context, record TaskRecord)
    GetTask(ctx context.Context, taskID string) (TaskRecord, error)
    GetTaskByWorkflowID(ctx context.Context, workflowID string) (TaskRecord, error)
    GetTasks(ctx context.Context, filter TaskFilter) ([]TaskRecord, error)

    // Guarded step writes: one atomic conditional statement each, returning the rows changed.
    ClaimStep(ctx context.Context, taskID string, claim StepClaim) (int64, error)
    WriteRenderState(ctx context.Context, taskID, stepID string, seq int64, state string, data map[string]any) (int64, error)
    PersistSubmission(ctx context.Context, taskID, stepID string, seq int64, data map[string]any) (int64, error)
    WriteDraft(ctx context.Context, taskID, stepID string, seq int64, data map[string]any) (int64, error)
    CompleteTask(ctx context.Context, taskID string, seq int64) (int64, error)

    // Guarded claim writes: the same kind of statement, on the claim columns only.
    ClaimTask(ctx context.Context, taskID, holder string, at time.Time) (int64, error)
    ReleaseTask(ctx context.Context, taskID, holder string) (int64, error)
}
```

**Contracts:**

- **`InitTask` is an upsert** keyed on `record.TaskID`. It creates the row (`StartTask`) and writes the coarse fields. It **must not write `ActiveStepID` or `Seq`**: those belong to the guarded statements, and a stale full-record save would move them backwards. The signature returns no error; if your store can fail, log and surface failures via your own observability.
- **`GetTask`** looks up by `TaskID` (the parent's step ID — see the architecture doc). When absent, it must return an error wrapping `store.ErrTaskNotFound` (checked with `errors.Is`), never panic. Any other failure must be returned as a different error: the orchestrator retries it, while it treats `ErrTaskNotFound` as final (a completion or hold for an unknown workflow is ignored, an HTTP read is a 404).
- **`GetTaskByWorkflowID`** looks up by `TaskWorkflowID` (the child workflow's Temporal ID). Used internally by `StartTaskStep` and `HandleTaskCompletion`. It must scan or index by that field, not by `TaskID`. Not-found and failed reads are reported as for `GetTask`.
- **`GetTasks`** returns each record that `filter.Matches`, once: every field is optional and narrows the result only when set. A non-empty `filter.CaseID` keeps the records of that case; a non-empty `filter.Roles` keeps the records whose `ReadRoles` contain at least one of them, so a record with no `ReadRoles` then never matches. Empty `Roles` (nil or no elements) applies no role filter, and the zero filter returns every record. `filter.ParentWorkflowID`, `filter.ActiveTemplateID` and `filter.State` keep the records whose `ParentWorkflowID`, `ActiveTaskTemplateID` and `State` equal them. Use `TaskFilter.Matches` as the reference for an in-memory store. Return the records without their data: leave `Data` nil and don't read it, since it is the one field that can be large and the listing never shows it. A failed read **must return an error**, never an empty result: a caller has to tell "no tasks" from "could not read the tasks". Backs `TaskManager.GetTasks`.
- **The five step methods** must each be a single atomic conditional write, with the guard inside the statement — not a read followed by a write:

  | Method              | Guard                                                                                          | Sets                                                                                       |
  |---------------------|------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------|
  | `ClaimStep`         | stored `seq <= claim.Seq`                                                                      | `active_step_id`, `seq`, `active_task_template_id`, `state`, `data` (replaced, not merged) |
  | `WriteRenderState`  | `active_step_id = stepID AND seq = seq`                                                        | `state`, `data`                                                                            |
  | `PersistSubmission` | `active_step_id = stepID AND seq = seq`                                                        | `data`, `state = ADVANCING`, `seq = seq + 1`                                               |
  | `WriteDraft`        | `active_step_id = stepID AND seq = seq AND state NOT IN (STARTING_STEP, ADVANCING, COMPLETED)` | `data` only                                                                                |
  | `CompleteTask`      | stored `seq <= seq`                                                                            | `state = COMPLETED`, `seq`                                                                 |

  Return the number of rows changed. **0 rows means the write was stale and was dropped; it is not an error.** Return an error only when the store failed.
- **The two claim methods** are conditional writes of the same kind, on `claimed_by` and `claimed_at` only. They must not change `seq` or the step columns, and the step methods and `InitTask` must not change the claim columns:

  | Method        | Guard                                                             | Sets                                                                            |
  |---------------|-------------------------------------------------------------------|---------------------------------------------------------------------------------|
  | `ClaimTask`   | (`claimed_by` is NULL or `holder`) and `state` is not `COMPLETED` | `claimed_by = holder`; `claimed_at = at`, unless `holder` already had the claim |
  | `ReleaseTask` | `claimed_by = holder`                                             | `claimed_by` and `claimed_at` to NULL                                           |

  Store an unclaimed task as NULL, not `""`, so the guard's `IS NULL` matches it. See [Task claims](#7-task-claims) for what the manager builds on these.

A GORM implementation is in `store/gorm`. It uses `taskflow_tasks` for task instances and
`taskflow_task_roles` for their roles.

The host manages the schema using `TaskRecordModel` and `TaskRoleModel` as the column and index
definitions. The task table includes these columns for step tracking, claims, and template lookup:

| Column | PostgreSQL definition |
|--------|-----------------------|
| `active_step_id` | `UUID NULL` |
| `seq` | `BIGINT NOT NULL DEFAULT 0` |
| `claimed_by` | `TEXT NULL` |
| `claimed_at` | `TIMESTAMPTZ NULL` |
| `task_template_id` | `TEXT NOT NULL DEFAULT ''` |

`InitTask` leaves the claim columns out of its insert. `ClaimTask` and `ReleaseTask` require
both claim columns, with NULL representing an unclaimed task.

### Concurrency

The store is called from multiple goroutines (Temporal worker pool, HTTP handlers). Your implementation must be safe for concurrent use. The demo uses a `sync.RWMutex`; a SQL-backed store gets this from the DB. The conditional writes are what make racing callers, retried activities and late attempts safe, so they must really be atomic.

### What "updated" means

Plugins mutate the in-memory `TaskRecord` pointer they receive in `PluginContext.Record`; the orchestrator persists the result with `WriteRenderState`, guarded so a step that is no longer the active one cannot write. You don't need to diff or track changes.

---

## 2. Implementing `TaskTemplateRegistry`

```go
type TaskTemplateRegistry interface {
    GetTaskTemplate(id string) (TaskTemplate, bool)
    GetStepTemplate(id string) (StepTemplate, bool)
    GetWorkflow(id string) (engine.WorkflowDefinition, bool)
    GetGenericTemplate(id string) (json.RawMessage, bool)
}
```

This is read-only from the orchestrator's perspective. How definitions get *into* your registry is your call — load from disk at startup (the demo does this with `demo/templates/*.json`), pull from a config service, hard-code them, etc.

| Method               | Resolves                                          | Used in                                                            |
|----------------------|---------------------------------------------------|--------------------------------------------------------------------|
| `GetTaskTemplate`    | `payload.TaskTemplateID` from the parent workflow | `StartTask`                                                        |
| `GetStepTemplate`    | `payload.TaskTemplateID` from the child workflow  | `StartTaskStep`                                                    |
| `GetWorkflow`        | `TaskTemplate.WorkflowID`                         | `StartTask`                                                        |
| `GetGenericTemplate` | `TaskTemplate.RenderConfigID`                     | `StartTask`, and each render (through `TaskRecord.TaskTemplateID`) |

The `TaskRecord` keeps only the render config's **id**. Every render resolves it again through the task's `ManifestVersion` (`renderconfig.Load`), so a task keeps the view of the manifest it started on, whatever is published later. Published artifacts never change, and the artifact `Set` keeps the files it loads, so this costs no fetch after the first.

See [`template-reference.md`](template-reference.md) for the JSON shapes.

---

## 3. Registering plugins

```go
pluginsReg := plugins.NewRegistry()
pluginsReg.Register("USER_INPUT", plugins.NewUserInputPlugin())
pluginsReg.Register("EXTERNAL_REVIEW", plugins.NewExternalReviewPlugin(dispatcher))
pluginsReg.Register("PAYMENT", plugins.NewPaymentPlugin(dispatcher))
```

The key — `"USER_INPUT"`, `"PAYMENT"`, etc. — is the `task_type` field in the **StepTemplate** JSON. When the task workflow activates a step node, the orchestrator looks up the step template, reads its `task_type`, and dispatches to the matching plugin.

`Register` returns an error if you double-register the same key. The registry is concurrency-safe.

If you don't want HTTP dispatch, pass `nil` and the built-in plugins fall back to `plugins.DefaultHTTPDispatcher`. For tests or fully local demos, pass your own `Dispatcher` (`func(ctx, url, taskID, payload) error`).

To write your own plugin, see [`plugin-author-guide.md`](plugin-author-guide.md).

---

## 4. Wiring the Temporal manager

The orchestrator depends on `engine.TemporalManager` from [`github.com/OpenNSW/core/workflow`](../../workflow) (imported as `engine`). You need **two** instances: one for the parent workflow queue and one for the task workflow queue.

```go
parentWorkflowManager := engine.NewTemporalManager(
    temporalClient,
    "default",                // must match the namespace temporalClient was dialed with
    "your-parent-queue",
    parentTaskHandler,        // called when a parent workflow hits a TASK node
    parentCompletionHandler,  // called when a parent workflow ends
)

taskWorkflowManager := engine.NewTemporalManager(
    temporalClient,
    "default",
    "your-task-queue",
    taskHandler,              // called when a task workflow activates a TASK node
    taskCompletionHandler,    // called when a task workflow ends
)
```

The handlers wire into the orchestrator:

```go
parentTaskHandler := func(ctx context.Context, p engine.TaskPayload) (map[string]any, error) {
    return tm.StartTask(ctx, p)
}

taskHandler := func(ctx context.Context, p engine.TaskPayload) (map[string]any, error) {
    return tm.StartTaskStep(ctx, p)
}

taskCompletionHandler := func(ctx context.Context, c engine.WorkflowCompletion) error {
    return tm.HandleTaskCompletion(ctx, c)
}
```

`parentCompletionHandler` is yours alone — the orchestrator doesn't need to be told when the parent journey ends.

### The chicken-and-egg

`taskWorkflowManager` is a constructor argument to `NewTaskManager`, but `taskHandler` (which `taskWorkflowManager` needs) calls into `tm`. The demo resolves this by declaring `var tm *orchestrator.TaskManager` early and assigning it after both managers are built:

```go
var tm *orchestrator.TaskManager

taskHandler := func(ctx context.Context, p engine.TaskPayload) (map[string]any, error) {
    if tm == nil {
        return nil, fmt.Errorf("task manager not initialised")
    }
    return tm.StartTaskStep(ctx, p)
}

// ... construct managers ...

tm = orchestrator.NewTaskManager(db, artifacts, pluginsReg, nil /* extensions */, taskWorkflowManager, onTaskCompleted, rdr)
```

---

## 5. The `onTaskCompleted` callback

```go
type TaskCompletedCallback func(parentWorkflowID, parentRunID, parentNodeID string, finalVariables map[string]any) error
```

Fires when a task workflow ends. The library hands you the parent coordinates it recorded at `StartTask` time, plus the final variables from the task workflow. **Your job is to resume the parked parent activity:**

```go
onTaskCompleted := func(parentWorkflowID, parentRunID, parentNodeID string, vars map[string]any) error {
    return parentWorkflowManager.CompleteActivation(
        context.Background(),
        parentWorkflowID,
        parentRunID,
        parentNodeID,
        vars,
    )
}
```

If you return an error, the orchestrator logs it, returns it to Temporal, and Temporal retries the whole completion, so the callback must tolerate being called again. **Return `CompleteActivation`'s error as it is:** when the parent's step is no longer pending, `CompleteActivation` returns `engine.ErrActivationNotPending`, and `HandleTaskCompletion` treats that as "an earlier attempt already woke the parent", which is success. `parentStepID` is the parent's **step ID**, which is what `CompleteActivation` takes.

---

## 6. The `Renderer`

```go
type Renderer interface {
    Render(ctx context.Context, config json.RawMessage, facts Facts) (json.RawMessage, error)
}
```

The renderer turns the task's render config + the task's current `(state, data)` into a `json.RawMessage` (e.g. a map of UI slot → component, a custom layout config, or schema). The library is deliberately agnostic about what your config or UI representation looks like — `Render` receives raw JSON and decides what to do.

`Facts` also carries `Claims map[string]bool` — authorization decisions the *caller* resolved before rendering, which a renderer may use to decide what this particular caller is allowed to see. taskflow makes no policy decision of its own; it only forwards them. Callers supply them per request through `ZoneViewAssembler.Assemble(ctx, record, claims)` and pass `nil` when their render configs gate nothing on a claim.

`demo/renderer.go` is a minimal state-keyed renderer: the config is `{state: {slot: component}}` and it picks the entry matching the current `State` (falling back to a `default` entry). Most real consumers will want something richer — templated payloads, schema lookups, role-based slot selection.

The render config is resolved through the task's manifest version (`renderconfig.Load`) on every render, so a manifest published after the task started does not change it.

---

## 7. Task claims

A claim records who is working a task, so the UI can show it and two people can avoid working the same task at once. For this MVP it is guidance. `CompleteTaskStep` does not read `claimed_by`: anyone who can call it can submit the active step. The split of work is:

- **taskflow stores claims.** `TaskManager.ClaimTask(ctx, taskID, holder)` and `ReleaseTask(ctx, taskID, holder)` are atomic, and task views carry `claimed_by` and `claimed_at`. Submitting a step does not check the holder.
- **Your host shows them.** It exposes claim and release endpoints, chooses the holder value, and shows who holds the claim. Submitting a step stays available to anyone who can call it.

The rules taskflow applies:

- A claim succeeds when the task is unclaimed or already claimed by `holder`. A repeat claim keeps the original `claimed_at`.
- A completed task cannot be claimed. A claim held when it completed is kept, as a record of who worked it, and can still be released.
- Only the holder can release. Releasing an unclaimed task succeeds, so a repeated release is harmless.
- A claim never changes the task's step or version, so it does not make an open view stale.
- The claim is on the task row, so it lasts for the whole task, across every step inside it. A loop **inside** the task workflow (for example, sending a form back for more information) keeps the claim. A loop in the **parent** workflow starts a new task, which starts unclaimed.

What your host needs to do:

1. **Choose the holder value.** Use a stable, internal user ID, not an email or a display name. taskflow treats it as opaque. Resolve it to a name when you build responses.
2. **Expose claim and release** for callers who can see the task, and map the errors (below).
3. **Show the claim in the UI.** `CompleteTaskStep` accepts a call from anyone and does not read `claimed_by`. For this MVP, a claim is guidance so two people can see who is working the task and avoid working it at once. Machine callers such as `CompleteTaskStepByToken` hold no claim and can still complete the step.
4. **Optionally hide actions in the view.** Pass a fact such as `claim:mine` in the claims you give the renderer, and use it in `visibleWhen.requireClaim` to hide actions from someone who does not hold the claim. That only changes what the view shows. The submit call is still accepted. The renderer rejects a render config that references a fact you did not pass, so pass every claim fact your configs use on every read, with `false` for the ones that don't hold.

| Error                                      | Returned by                | HTTP                                     |
|--------------------------------------------|----------------------------|------------------------------------------|
| `ErrHolderRequired`                        | `ClaimTask`, `ReleaseTask` | 400                                      |
| `ErrTaskNotFound`                          | `ClaimTask`, `ReleaseTask` | 404                                      |
| `*ClaimHeldError` (matches `ErrClaimHeld`) | `ClaimTask`                | 409; its `Holder` says who has the claim |
| `ErrTaskCompleted`                         | `ClaimTask`                | 409                                      |
| `ErrNotClaimHolder`                        | `ReleaseTask`              | 403                                      |

"Claim" here is not `TaskStore.ClaimStep`, which makes a step the task's active step, and not the claims passed to the renderer (`renderer.Facts.Claims`), which are authorization facts such as `role:officer`.

---

## Error semantics

`ErrStaleStep` and `ErrStepConflict` (a plugin's `Resume` refused the call because the step's state moved on) are for your HTTP layer to map to 409, and `ErrStepIDRequired` (see `CompleteTaskStep`) to 400. `ErrStepNotGuarded` (see [Requiring an authorization extension](#requiring-an-authorization-extension)) maps to 403. `ErrTaskNotFound`, from `CompleteTaskStep`, `GetTaskRenderInfo`, `SaveDraft` and the claim methods, maps to 404. It is the same value as `store.ErrTaskNotFound`. Any other error from these methods (the store could not read the task, for example) is not a 404: answer it with 5xx so the client retries. The claim errors are listed in [Task claims](#7-task-claims). `engine.ErrActivationNotPending` is what `CompleteActivation` returns for a step that already completed or never existed.

The orchestrator uses two sentinel errors to signal "this isn't really an error, the workflow should park":

| Sentinel                                                         | Returned by                                         | Meaning                                                                                                                                         |
|------------------------------------------------------------------|-----------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------|
| `activity.ErrResultPending` (from `go.temporal.io/sdk/activity`) | `StartTask`, `StartTaskStep` (when plugin suspends) | The step waits for a completion: its activity ends, and its node waits in the workflow, with no timeout, until `CompleteActivation` resumes it. |
| `plugins.ErrSuspended`                                           | A plugin's `Execute` method                         | "I dispatched the work; don't advance the workflow until something external resumes me."                                                        |

`StartTaskStep` translates `ErrSuspended` from a plugin into `ErrResultPending` for Temporal. Both are normal happy-path values, not failures.

A real error from `StartTask` / `StartTaskStep` (template not found, plugin failed) is logged and returned to Temporal, which will retry per your workflow's retry policy.

---

## What `StartTask` does, step by step

```go
func (tm *TaskManager) StartTask(ctx context.Context, payload engine.TaskPayload) (map[string]any, error) {
    // 1. Resolve TaskTemplate → workflow definition → render config
    // 2. Reject if the child workflow has parallel gateways
    // 3. taskID := payload.ActivationID (the parent's step ID); taskWorkflowID := "task-wf-" + taskID
    // 4. Build the initial Data map from payload.Inputs (setNestedKey for dotted keys)
    // 5. Persist TaskRecord (state=STARTING, parent coords, render config id)
    // 6. Start the child task workflow on the task queue
    // 7. Fire the task template's TASK_STARTED extensions with payload.Inputs (errors are logged)
    // 8. Return activity.ErrResultPending — the parent's node waits for the task to complete
}
```

Note that **`StartTask` returns `ErrResultPending` even on success**. The parent's activity ends there, and the parent workflow doesn't get the task's result until `onTaskCompleted` completes its node later.

## What `StartTaskStep` does

```go
func (tm *TaskManager) StartTaskStep(ctx context.Context, payload engine.TaskPayload) (map[string]any, error) {
    // 1. Load the task by its workflow ID, the template, and the plugin
    // 2. Claim the step: ClaimStep(stepID, seq), guarded by seq.
    //    0 rows → a late or duplicate attempt: return ErrStaleStep (non-retryable) BEFORE the plugin runs
    // 3. Run the plugin on an in-memory copy of the record (it may dispatch externally)
    // 4. WriteRenderState, guarded by the active step and seq; 0 rows is success
    // 5. ErrSuspended → activity.ErrResultPending; otherwise return the data (sync completion)
}
```

## What `CompleteTaskStep` does

```go
func (tm *TaskManager) CompleteTaskStep(ctx context.Context, taskID, stepID string, payload map[string]any) error {
    // 0. stepID is required (ErrStepIDRequired → 400)
    // 1. Pre-check the row: task not completed and stepID is the active step (else ErrStaleStep → 409)
    // 2. Pre-resume extensions on copies of the record and payload (authz, validation): SYNC ones (the
    //    default) inline, able to refuse the call; then any ASYNC ones to the Dispatcher. With
    //    WithRequiredPreResumeExtensions, a template missing a required SYNC one is refused first (ErrStepNotGuarded → 403)
    // 3. TemporalManager.CompleteActivation(TaskWorkflowID, stepID, payload). Exactly one caller wins;
    //    a step that is not pending fails with ErrStaleStep and nothing is written
    // 4. PersistSubmission (state ADVANCING, seq+1), guarded; 0 rows is success
    // 5. Post-resume extensions by their mode: ASYNC (the default) to the Dispatcher (a goroutine by
    //    default), SYNC awaited; errors logged either way
}
```

The portal calls this with the `step_id` its task view reported and whatever payload makes sense for the current step. The shape is typed by your step templates and plugins, not by the orchestrator. A nil return means the workflow **accepted** the step; the row shows `ADVANCING` (or the next step) from then on, so clients refetch instead of assuming the state. Map `ErrStepIDRequired` to 400 and `ErrStaleStep` to 409.

An external system that calls back is addressed by the **callback token** the dispatch carried in `X-Task-ID` (see `plugins.CallbackToken`): call `CompleteTaskStepByToken(ctx, token, payload)`. A malformed token returns an error wrapping `callbacktoken.ErrInvalid` (400). The receiver should also use the token as its idempotency key: it is the same on every retry of one step's dispatch and different for every step.

An external system that calls back with its own reference instead of the token (a case or order number, say) is addressed by finding the task that waits on it. Map the reference to its case, list the case's task waiting in that step with `GetTasks`, and complete the step it is on:

```go
tasks, err := tm.GetTasks(ctx, store.TaskFilter{CaseID: caseID, ActiveTemplateID: "await_payment", State: "QUEUED_EXTERNALLY"})
switch {
case err != nil:
    // The tasks could not be read: answer 5xx so the sender retries. Never acknowledge here.
case len(tasks) == 0:
    // Nothing is waiting (a duplicate callback, say): acknowledge.
case len(tasks) > 1:
    // The filter is ambiguous: fail rather than pick one.
default:
    err = tm.CompleteTaskStep(ctx, tasks[0].TaskID, tasks[0].StepID, payload)
}
```

### Requiring an authorization extension

`CompleteTaskStep` and `SaveDraft` run the `PRE_RESUME` extensions the active step's template declares, and only those. A template that declares none resumes for any caller who reaches these methods, and with no extensions registry no extension runs at all. If an extension of yours decides who may act, require it:

```go
tm := orchestrator.NewTaskManager(db, registry, pluginsRegistry, extensionsRegistry, wf, onTaskCompleted, renderer,
    orchestrator.WithRequiredPreResumeExtensions("authz"))
```

Both methods then refuse, with `ErrStepNotGuarded` and before anything runs or is written, a step whose template does not declare every required id as a `SYNC` extension of its `PRE_RESUME` phase (`SYNC` is the default there, so leave `mode` out), and every step when the extensions registry is nil. A required id declared `ASYNC` does not count, since it cannot refuse the call. A required extension that is declared but not registered is refused too, as any unregistered `SYNC` `PRE_RESUME` extension is. It is off by default. Turn it on once every template that parks declares the extension; any that doesn't can no longer be completed.

### How extensions run

The template sets two things for each extension. The extension's code sets neither:

- **`phase`**: where in the lifecycle it runs. A step template declares the step phases (`PRE_RESUME`, `POST_RESUME`); a task template declares the task phases (`TASK_STARTED`, `TASK_COMPLETED`). A phase on the wrong kind of template, or one that doesn't exist, fails the template's load.
- **`mode`**: whether the call waits for it. `SYNC` runs it inline; `ASYNC` hands it to the `Dispatcher` and the call carries on. Leave it out to use the phase's default.

```json
"extensions": [
  { "id": "authz",        "phase": "PRE_RESUME" },
  { "id": "audit",        "phase": "POST_RESUME", "mode": "SYNC" },
  { "id": "notify-agent", "phase": "POST_RESUME" }
]
```

| Phase | Default mode | `SYNC` | `ASYNC` |
|---|---|---|---|
| `PRE_RESUME` | `SYNC` | inline, before the step resumes; an error refuses the call | dispatched before the step resumes; errors are logged |
| `POST_RESUME` | `ASYNC` | inline, after the submission is accepted; errors are logged | dispatched after the submission is accepted; errors are logged |
| `TASK_STARTED` | `ASYNC` | inline, once the task's workflow has started; errors are logged | dispatched once the task's workflow has started; errors are logged |
| `TASK_COMPLETED` | `ASYNC` | inline, once the task is marked completed and before the parent step is woken; errors are logged | dispatched once the task is marked completed, before the parent step is woken; errors are logged |

Only a `SYNC` extension in `PRE_RESUME` can refuse the call. Every other phase runs after its change has happened (the step has advanced, the task's workflow has started, the task has completed), which cannot be undone. A declared extension that is not registered is treated like one that failed.

Within a phase the `SYNC` extensions run first, in the order declared, and the `ASYNC` ones are dispatched only once they have all finished. In `PRE_RESUME` a failing `SYNC` extension refuses the call and nothing is dispatched, so no `ASYNC` extension runs for a call a `SYNC` extension refused. In every other phase a `SYNC` failure is only logged, and the `ASYNC` ones are still dispatched: the change has happened either way.

The `SYNC` extensions of a phase share one deep copy of the record and payload, and the `ASYNC` extensions of that phase share another. Within a group, a later extension sees changes an earlier extension made to that copy. The two groups never see each other's changes, and the caller's record and payload are never changed. This holds for JSON-shaped values (`map[string]any`, `[]any` and scalars), which is what decoding a request body produces; a typed container such as a `[]string` that Go code puts in a payload is shared, not copied. Each extension's context carries an `extensions.Invocation` (read it with `extensions.InvocationFrom(ctx)`) naming the phase it runs in.

`mode` must be `SYNC` or `ASYNC`, in upper case; a template with any other value fails to load. Before overriding a default:

- **`PRE_RESUME` with `ASYNC` does not guard.** Never use it for authorization: a required extension declared `ASYNC` is refused with `ErrStepNotGuarded` (see [Requiring an authorization extension](#requiring-an-authorization-extension)). It is also dispatched before the call is accepted, so it runs for calls that are rejected afterwards: by the plugin's `Resume`, by the workflow (`ErrStaleStep`), or by the draft write. It runs on every draft save too. It must have no side effects that assume the call succeeded: use it to observe attempts (a metric, an attempt log), never to announce a submission. For that, use `POST_RESUME`.
- **`POST_RESUME` with `SYNC` adds its time to the call.** It runs on the call's context: the request's, which a caller hanging up cancels, unless the step's plugin implements `plugins.Resumer` and resumed the step. Then the call has already moved to a context the caller cannot cancel, bounded by `resumeCompletionTimeout` (30 seconds), which the extension shares with completing the step. Its errors still do not reach the caller.
- **A task phase with `SYNC` holds up the task.** A `SYNC` `TASK_STARTED` extension delays `StartTask` returning, and a `SYNC` `TASK_COMPLETED` extension delays waking the parent step.

The task phases fire inside Temporal Activities (`StartTask` and `HandleTaskCompletion`), which Temporal retries, so they are at-least-once: an extension in either can run more than once for the same task. `TASK_COMPLETED` fires again whenever waking the parent fails and the completion is retried. Make such an extension safe to repeat, for example by keying what it writes on the task ID.

By default each `ASYNC` run gets its own goroutine, and a process that stops first loses it. To bound concurrency, recover panics, or run `ASYNC` extensions inline in tests, pass your own:

```go
tm := orchestrator.NewTaskManager(..., orchestrator.WithDispatcher(orchestrator.DispatcherFunc(
    func(ctx context.Context, run func(context.Context)) { pool.Submit(func() { run(ctx) }) },
)))
```

Anything that must happen belongs in a workflow step, not in an extension that cannot refuse the call.

## What `HandleTaskCompletion` does

```go
func (tm *TaskManager) HandleTaskCompletion(ctx context.Context, c engine.WorkflowCompletion) error {
    // 1. CompleteTask(taskID, c.Seq): COMPLETED, guarded so it only matches if no later step exists
    //    If that marked the row, fire the task template's TASK_COMPLETED extensions with
    //    c.FinalVariables (errors are logged; a cancelled task fires nothing)
    // 2. Then wake the parent through onTaskCompleted.
    //    engine.ErrActivationNotPending from it means an earlier attempt already woke the parent: success
}
```

The completion is written first and each half is safe to repeat, so a crash between them is repaired by Temporal retrying the call. A completed row does not short-circuit the retry.

---

## Production-readiness checklist

Things the demo cuts corners on, that you'll want for a real deployment:

- **Durable `TaskStore`.** The demo writes JSON to `/tmp`. Use Postgres / Spanner / DynamoDB.
- **Idempotent `onTaskCompleted`.** Temporal retries; you must tolerate replay.
- **Observability.** Plugins log via `log.Printf`. Replace with your structured logger; surface task state transitions, plugin errors, and callback failures to your observability stack.
- **Schema.** Add `active_step_id` and `seq` to your task table (section 1) before deploying a version that uses the guarded writes, and `claimed_by` and `claimed_at` before using task claims.
- **Plugin error handling.** Decide what should retry vs. fail-fast. The orchestrator currently surfaces non-`ErrSuspended` plugin errors to Temporal, which will retry per the activity's retry policy.
- **Authorisation.** `CompleteTaskStep` accepts any payload for any known task unless a `PRE_RESUME` extension refuses it. Authenticate at your HTTP layer, authorize in an extension, and require that extension with `WithRequiredPreResumeExtensions` so a template that forgets it fails closed. A task claim is not part of that check (see [Task claims](#7-task-claims)).

---

## See also

- [`architecture.md`](architecture.md) — the conceptual model
- [`frontend-guide.md`](frontend-guide.md) — what your portal calls
- [`plugin-author-guide.md`](plugin-author-guide.md) — extending behaviour
- [`template-reference.md`](template-reference.md) — the JSON shapes
