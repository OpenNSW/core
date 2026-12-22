# Template Reference

JSON shapes for everything you register with the orchestrator: task templates, step templates, workflow definitions, and render configs.

> Prerequisite: read [`architecture.md`](architecture.md). This document is the schema reference; the architecture doc explains what each piece is *for*.

---

## The four template kinds

| Kind                | Go type                                                   | Resolves via                                         | Used at                                     |
|---------------------|-----------------------------------------------------------|------------------------------------------------------|---------------------------------------------|
| Task template       | `orchestrator.TaskTemplate`                               | `payload.TaskTemplateID` (from parent workflow node) | `StartTask`                                 |
| Step template    | `orchestrator.StepTemplate`                            | `payload.TaskTemplateID` (from task workflow node)   | `StartTaskStep`                              |
| Workflow definition | `engine.WorkflowDefinition` (from `go-temporal-workflow`) | `TaskTemplate.WorkflowID`                            | `StartTask`                                 |
| Render config       | raw JSON                                                  | `TaskTemplate.RenderConfigID`                        | `StartTask`, and each render (`renderconfig.Load`) |

All four live in your `TaskTemplateRegistry` implementation. How you load them — JSON on disk (the demo does this), a config service, a database — is your call.

---

## Task template

The macro definition of a task: which child workflow runs it, and which render config shapes its UI.

```go
type TaskTemplate struct {
    ID             string `json:"id"`
    Type           string `json:"type"`
    WorkflowID     string `json:"workflow_id"`
    RenderConfigID string `json:"render_config_id"`
    Claimable      bool       `json:"claimable"`
    Read           ReadPolicy `json:"read"` // Roles []string `json:"roles"`
    Extensions     []ExtensionConfig `json:"extensions,omitempty"`
}
```

| Field              | Required | Purpose                                                                                                                        |
|--------------------|----------|--------------------------------------------------------------------------------------------------------------------------------|
| `id`               | yes      | Unique within the registry. Matches `payload.TaskTemplateID` from the parent workflow.                                         |
| `type`             | yes      | User-facing category, surfaced as `TaskView.TaskType`. Convention: uppercase domain noun (`APPLICATION`, `REVIEW`, `RENEWAL`). |
| `workflow_id`      | yes      | Resolves to an `engine.WorkflowDefinition` — the child workflow this task runs.                                                |
| `render_config_id` | yes      | Resolves to a render config (raw JSON, read on each render).                                                                       |
| `claimable`        | no       | `true` says the task can be claimed, so the others see who is working it. Omitted or `false`: the task has no claims. Must be a boolean. Taskflow does not enforce it: the host offers claims, and calls `ClaimTask`, only for a claimable task. |
| `extensions`       | no       | Extensions to run when the task starts or completes: `{"id", "phase", "mode", "properties"}` each, in a task phase (`TASK_STARTED` or `TASK_COMPLETED`; see [Extensions](#extensions)). A step phase, an unknown phase or an invalid `mode` fails the template's load. |
| `read.roles`       | no       | The roles that may read the task, in precedence order: a caller holding several reads it as the first one listed. Opaque to taskflow, which does not enforce them; the host decides which roles a caller holds. Empty: the host decides alone. A null or empty role is refused. |

**Example** (`demo/templates/task_phyto_application_task.json`):

```json
{
  "id": "demo_phyto_application_task",
  "type": "APPLICATION",
  "workflow_id": "Phyto_Application_Flow_v1",
  "render_config_id": "phyto_render_config"
}
```

`StartTask` copies `read.roles` to the task (`store.TaskRecord.ReadRoles`), and the gorm store writes one `taskflow_task_roles (task_id, role, case_id)` row per role in the same transaction as the task row. They never change afterwards, so editing a template affects only tasks started from a later manifest version. A host decides who may open a task by matching the caller's roles against these rows: `TaskManager.GetTasks(ctx, store.TaskFilter{CaseID: caseID, Roles: roles})` lists the tasks listing at least one of the roles the host says the caller holds (in one case, or every case when `CaseID` is empty), or the host joins its own record of who holds each role on a case, on `(case_id, role)`. A task whose template lists no roles gets no rows, so a filter with `Roles` set never returns it; a filter without `Roles` (an admin listing, say) does. `GetTasks` is a query, not an access check: leaving `Roles` out lists tasks regardless of who may read them. What a caller may see or do inside an open task is not set here: sections are gated by `visibleWhen.requireClaim`, and submissions by the `PRE_RESUME` extensions.

The parent workflow refers to this task by `id`. When the parent hits a TASK node carrying `task_template_id: "demo_phyto_application_task"`, the orchestrator:

1. Looks up this template.
2. Looks up the workflow definition `Phyto_Application_Flow_v1`.
3. Checks that render config `phyto_render_config` exists, and keeps the template's id as `TaskRecord.TaskTemplateID`. Each render loads the render config through that template and the task's manifest version.

---

## Step template

The definition of a single interaction step *inside* a task workflow.

```go
type StepTemplate struct {
    ID               string          `json:"id"`
    PluginType       string          `json:"task_type"` // plugin routing key; unrelated to TaskTemplate.Type
    PluginProperties json.RawMessage `json:"plugin_properties"`
    OutputNamespace  string          `json:"output_namespace,omitempty"`
    Extensions       []ExtensionConfig `json:"extensions,omitempty"`
    Draft            *DraftConfig    `json:"draft,omitempty"`
}
```

| Field               | Required                | Purpose                                                                                                                                                                                               |
|---------------------|-------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `id`                | yes                     | Unique within the registry. Matches `payload.TaskTemplateID` from the task workflow node.                                                                                                             |
| `task_type`         | yes                     | **Plugin lookup key.** Must match the string used in `pluginsReg.Register(taskType, plugin)`.                                                                                                         |
| `plugin_properties` | varies                  | Free-form JSON passed verbatim to the plugin's `Execute`. Shape is owned by the plugin.                                                                                                               |
| `output_namespace`  | for submission steps | Top-level slot in `TaskRecord.Data` where `CompleteTaskStep` payloads are written. Required for any step that accepts an external submission. Without it, submitted payloads are dropped (logged). |
| `extensions`        | no                      | Extensions to run when the step is submitted or a draft is saved: `{"id", "phase", "mode", "properties"}` each, in a step phase (`PRE_RESUME` or `POST_RESUME`; see [Extensions](#extensions)). A task phase, an unknown phase or a `mode` other than `SYNC` or `ASYNC` fails the template's load. |
| `draft`             | no                      | `{"command": "save_as_draft"}` lets `SaveDraft` store partial input for the step without completing it (see below). Needs `output_namespace`; the template fails to load otherwise. |

### Drafts

A step with `draft` accepts `SaveDraft(ctx, taskID, stepID, payload)`. The payload replaces the step's `output_namespace` slot of the task data, as a submission does, but the step is not completed: the workflow is not called, and the step ID, state and version do not change. The next render shows the draft, a submission replaces it, and the next step starts from its mapped inputs, so a draft never reaches the workflow. Because the workflow never sees a draft, the step's `output_mapping` can mark its outputs required.

`draft.command` is the command the draft is authorized as: the `PRE_RESUME` extensions run with it as `__command`, whatever the caller sent, so an authz rule names it like any other command (`"PENDING_USER": {"save_as_draft": [...]}`). `POST_RESUME` extensions do not run for a draft.

```json
{
  "id": "apply--user-input",
  "task_type": "USER_INPUT",
  "output_namespace": "userform",
  "plugin_properties": {},
  "draft": { "command": "save_as_draft" }
}
```

### Extensions

Step templates and task templates both declare extensions. Each entry names a registered extension (`id`), the lifecycle point it runs at (`phase`), how it runs (`mode`), and its own configuration (`properties`, passed verbatim):

```json
"extensions": [
  { "id": "authz", "phase": "PRE_RESUME", "properties": { "PENDING_USER": { "submit": ["applicant"] } } },
  { "id": "notify-agent", "phase": "POST_RESUME" }
]
```

A task template declares the task phases the same way:

```json
"extensions": [
  { "id": "audit", "phase": "TASK_COMPLETED", "mode": "SYNC" },
  { "id": "notify-agent", "phase": "TASK_STARTED" }
]
```

| Field        | Required | Values |
|--------------|----------|--------|
| `id`         | yes      | The id the extension is registered under in the extensions registry. |
| `phase`      | yes      | One of the phases below. It must belong on the kind of template that declares it. |
| `mode`       | no       | `SYNC` (the call waits) or `ASYNC` (handed off; the call does not wait). Defaults to the phase's default below. Upper case only. |
| `properties` | no       | Free-form JSON owned by the extension. |

| Phase            | Declared on   | Runs                                                                 | Default mode | Can refuse |
|------------------|---------------|----------------------------------------------------------------------|--------------|------------|
| `PRE_RESUME`     | step template | before the step resumes, on a submission or a draft save              | `SYNC`       | yes, when `SYNC` |
| `POST_RESUME`    | step template | after the submission is accepted                                      | `ASYNC`      | no         |
| `TASK_STARTED`   | task template | once the task's workflow has started; the payload is the task's inputs | `ASYNC`      | no         |
| `TASK_COMPLETED` | task template | once the task is marked completed, before the parent step is woken; the payload is the workflow's final variables | `ASYNC` | no |

A template that declares an unknown phase, or a phase of the other kind of template, fails to load. Phases are upper case only.

Leave `mode` out unless you mean to change how an extension runs: an authorization extension must stay `SYNC`. A `PRE_RESUME` extension set to `ASYNC` runs before the call is accepted, so it also runs for calls that are then rejected, and on every draft save. It must have no side effects that assume the call succeeded; to react to a submission, declare it in `POST_RESUME`. What each combination does is in the integration guide's [How extensions run](integration-guide.md#how-extensions-run).

**Example** (`demo/templates/subtask_demo_generic_user_input.json`):

```json
{
  "id": "demo_generic_user_input",
  "task_type": "USER_INPUT",
  "output_namespace": "userform",
  "plugin_properties": {}
}
```

The plugin takes no configuration; `output_namespace` declares where submission payloads land — every `CompleteTaskStep` body for this step is written verbatim to `record.Data["userform"]`.

A more typical example:

```json
{
  "id": "applicant_confirmation_email",
  "task_type": "EMAIL",
  "plugin_properties": {
    "template_id": "phyto_confirmation_v2",
    "to_field": "userform.applicant_email"
  }
}
```

(No `output_namespace` here — this step runs synchronously inside the workflow and never receives a `CompleteTaskStep` call, so there's nothing to scope.)

### Why `output_namespace` exists

`CompleteTaskStep` is the external entry point for resuming a parked step with a payload. Without a scoping rule, callers could write *any* top-level key to `record.Data` — including keys owned by previous steps or internal coordinates like `_task_id`. That's a data-integrity hazard.

So writes are confined: the active step's `output_namespace` is the *only* top-level key the payload may land in. The frontend submits the inner form object; the orchestrator stamps the slot. A misconfigured template (missing `output_namespace`) results in the payload being dropped with a warning log — the workflow still resumes, so a config mistake doesn't break a running task.

The snapshot is stored on the `TaskRecord` (as `ActiveOutputNamespace`) at `StartTaskStep` time, so subsequent `CompleteTaskStep` calls read it directly without re-resolving the registry.

The plugin (`EMAIL` in this example) unmarshals `plugin_properties` into its own typed config — see [`plugin-author-guide.md`](plugin-author-guide.md) for that side.

**Note** there is no `render_config_id` on a step template. Render configs are task-level — the same rendered view changes by `State`, and `State` is what plugins mutate.

---

## Workflow definition

Workflow definitions come from the [`go-temporal-workflow`](https://github.com/OpenNSW/go-temporal-workflow) engine — the orchestrator just consumes them. Refer to that project's docs for the authoritative schema; here is the shape relevant to this orchestrator.

A workflow is a graph of nodes connected by edges. Node types that matter for tasks:

- **`START`** / **`END`** — entry / exit
- **`TASK`** — in a *parent* workflow, this is what activates `StartTask`. In a *task* workflow, this is what activates `StartTaskStep`. Carries a `task_template_id` referencing either a `TaskTemplate` or a `StepTemplate`.
- **`GATEWAY`** — branching. Several gateway types exist; **parallel and inclusive splits are rejected** by `StartTask` (see [`architecture.md`](architecture.md) on the no-parallel-steps constraint).

**Demo files:**

- `demo/templates/graphs/workflow_phyto_journey.json` — parent workflow
- `demo/templates/graphs/*.json` — task workflows

If you're authoring these by hand, you'll typically:

1. Load the JSON in your registry: `registry.RegisterWorkflow(def)`.
2. Reference the workflow's `id` from a `TaskTemplate.workflow_id`.

---

## Render config

Render configs are **raw JSON** from the orchestrator's perspective — it never parses them. A task names its task template by `TaskRecord.TaskTemplateID`; `renderconfig.Load` resolves the template's render config through the task's manifest version, and the bytes are passed straight to your `Renderer.Render(ctx, config, facts)` implementation.

This means the schema is **whatever your renderer expects**. The demo's `SimpleRenderer` uses a state-keyed shape:

```json
{
  "id": "phyto_render_config",
  "STARTING": {
    "primary": { "type": "markdown", "payload": "Starting your phyto application…" }
  },
  "PENDING_USER": {
    "primary": { "type": "markdown", "payload": "Please complete the applicant form." }
  },
  "QUEUED_EXTERNALLY": {
    "primary": { "type": "markdown", "payload": "Your application is queued with the reviewing agency." }
  },
  "COMPLETED": {
    "primary": { "type": "markdown", "payload": "Your phyto application is complete." }
  },
  "default": {
    "primary": { "type": "markdown", "payload": "(no view configured for this state)" }
  }
}
```

`SimpleRenderer.Render(ctx, config, facts)` looks up `config[facts.State]`, falling back to `config["default"]`. Each entry is a `RenderResult` — a `slot → UIComponent` map.

`UIComponent`:

```go
type UIComponent struct {
    Type    string          `json:"type"`    // "markdown", "jsonforms", etc.
    Payload json.RawMessage `json:"payload"`
}
```

The `Type` strings (`"markdown"`, `"jsonforms"`, …) are conventions between your renderer and your frontend — not enforced by the library.

### Richer renderers

`SimpleRenderer` is intentionally minimal. Real consumers typically want:

- **Templated payloads.** Substitute `Record.Data` values into the payload (e.g. `"Hello {{userform.applicant_name}}"`).
- **Conditional slots.** A `sidebar` slot only when the user is a reviewer.
- **Schema lookups.** A `jsonforms` payload may reference a separate JSON Schema file, fetched by the renderer at render time.

The interface (`Renderer.Render(context.Context, json.RawMessage, Facts) (json.RawMessage, error)`) is deliberately open — write whatever fits your UI.

### The `zoneview` renderer

`renderer/zoneview.TaskRenderer` is a richer renderer backed by `uiprojector`. Its render config has three top-level blocks:

```json
{
  "id": "cda-apply-coconut-cert-flow:render",
  "sections": {
    "feedback": {
      "templateId": "cda-apply-coconut-cert--feedback",
      "title": "Officer Feedback & Deficiencies",
      "projector": "MARKDOWN",
      "dataKey": "rejection_reason",
      "visibleWhen": { "states": ["PENDING_USER"], "requireDataKey": "rejection_reason" }
    },
    "user_form": {
      "templateId": "cda-apply-coconut-cert--user-form",
      "title": "CDA Export Coconut Certificate Application",
      "projector": "FORM",
      "dataKey": "userform",
      "handles": [
        { "command": "submit", "label": "Submit Application", "element": "primary_action" }
      ]
    }
  },
  "layouts": {
    "layout_1": ["feedback", "user_form"]
  },
  "states": {
    "PENDING_USER": {
      "order": { "$ref": "#/layouts/layout_1" },
      "actions": [{ "command": "submit" }]
    },
    "COMPLETED": { "order": { "$ref": "#/layouts/layout_1" } }
  }
}
```

- **`sections`** — what can be shown. `visibleWhen` decides whether a section is visible for the current state, data and claims; `handles` are the buttons it offers.
- **`layouts`** — named orderings. Each is a permutation of **all** section keys and expresses relative order only, never visibility. States that agree on the relative order of the sections they show can share one layout.
- **`states`** — per state, `actions` lists the commands legal in it (a section's handle is sent only if its command is listed), and `order` references the layout to render in. The reference must have the form `#/layouts/<name>` and name a defined layout, or rendering fails.

The rendered view is the layout filtered down to the visible sections. A visible section the layout doesn't list is rendered after the listed ones; a state without `order` renders its sections sorted by key. See the [frontend guide](frontend-guide.md#the-zoneview-convention) for the output shape.

### Snapshot semantics

When `StartTask` runs, the render config's bytes are copied into `TaskRecord.RenderConfig`. **Subsequent edits to the registry don't affect existing tasks.** This is intentional:

- Audit: replaying a task months later renders the same view it did originally.
- Migration safety: changing a render config doesn't break tasks already in flight.

If you need to push a new config to existing tasks, you'd have to update `TaskRecord.RenderConfig` directly via `InitTask` — there's no built-in API for that, and it's a deliberate friction.

---

## How they connect

```
[Parent Workflow node]
        │
        │ task_template_id: "demo_phyto_application_task"
        ▼
[TaskTemplate]
        ├── workflow_id: "Phyto_Application_Flow_v1"      ─► [WorkflowDefinition]   (child workflow runs)
        └── render_config_id: "phyto_render_config"       ─► [Render config JSON]   (read on each render)


[Task Workflow node]
        │
        │ task_template_id: "demo_generic_user_input"
        ▼
[StepTemplate]
        ├── task_type: "USER_INPUT"                       ─► [Plugin registered as "USER_INPUT"]
        ├── plugin_properties: {...}                      ─► passed verbatim to plugin.Execute
        └── output_namespace: "userform"                  ─► CompleteTaskStep payload → record.Data["userform"]
```

Two distinct "TaskTemplateID" namespaces — one for tasks, one for steps — both resolved through the same registry interface but via different methods (`GetTaskTemplate` vs `GetStepTemplate`). Don't reuse an ID across the two; even though the registry stores them in separate maps, it'll trip up anyone reading the templates.

---

## Loading at startup

The demo loads from disk:

```go
registry := NewTemplateRegistry()
if err := loadTemplates(registry, "demo/templates"); err != nil {
    log.Fatalln("Failed to load task template registry:", err)
}
```

`loadTemplates` walks the directory, identifies each file by shape, and calls the appropriate `Register*` method on `TemplateRegistry`. For your service:

- **Static JSON** — copy the demo's loader.
- **Database-backed** — implement `TaskTemplateRegistry` to read from your tables on demand, or load on boot.
- **Hot reload** — keep the registry thread-safe; swap entries at runtime. Existing tasks are unaffected (each resolves its templates, render config included, through the manifest version it started on), but newly-started tasks pick up the new versions.

---

## Validation tips

The orchestrator does minimal validation — bad templates surface as runtime errors deep inside `StartTask`/`StartTaskStep`. For a smoother authoring experience:

- **At load time**, verify every `TaskTemplate.WorkflowID` resolves, and every `RenderConfigID` resolves.
- **At load time**, verify every `StepTemplate.PluginType` has a registered plugin.
- **At test time**, run a smoke test that drives a happy-path workflow end-to-end (`demo/renderer_test.go` is an example).

---

## See also

- [`integration-guide.md`](integration-guide.md) — how the registry plugs into the orchestrator
- [`plugin-author-guide.md`](plugin-author-guide.md) — the `plugin_properties` consumer side
- [`frontend-guide.md`](frontend-guide.md) — what the rendered output ends up looking like