// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// ErrWorkflowNotFound is returned by Manager.GetStatus when the backing engine has no queryable
// execution for the given ID. This covers an ID that was never used, but also one whose execution
// is no longer queryable for any other reason (e.g. its history has aged out of the engine's
// retention) — a Manager implementation cannot always tell the two apart. Callers should check
// for ErrWorkflowNotFound with errors.Is rather than inspecting the underlying runtime's error
// types, so they stay agnostic to whatever engine backs the Manager.
var ErrWorkflowNotFound = errors.New("workflow execution not found")

// ErrActivationNotPending is returned by Manager.CompleteActivation when the addressed step is not waiting to be
// completed: it already completed, or the workflow ended, or no such step ever existed. Nothing was
// changed. It is how a caller learns its call was late or a duplicate, for example one for an
// earlier run of a node the workflow has since moved past. Check for it with errors.Is.
var ErrActivationNotPending = errors.New("step is not pending: it already completed or does not exist")

// ExecutionStatus defines the allowed states for a workflow instance.
type ExecutionStatus string

// Execution status constants for workflows.
const (
	StatusRunning   ExecutionStatus = "RUNNING"
	StatusCompleted ExecutionStatus = "COMPLETED"
	StatusFailed    ExecutionStatus = "FAILED"
)

// TaskPayload represents the contextual data sent to the task executor
// when the workflow engine reaches a "TASK" node. It contains the necessary coordinates
// for the task executor to identify the work and eventually report back.
type TaskPayload struct {
	// WorkflowID is the unique identifier for the overall business process instance.
	WorkflowID string
	// RunID is the unique identifier for this specific execution attempt.
	RunID string
	// NodeID is the ID of the graph node in the workflow definition (Node.ID). It names the
	// definition, not one run: a node revisited by a loop has the same NodeID each time. Use
	// ActivationID to address one run.
	NodeID string
	// ActivationID identifies this run of the node. It is unique within the workflow, is the ID of the
	// Temporal Activity, and is what Manager.CompleteActivation takes to complete this run. It is derived
	// deterministically from the workflow ID, NodeID and Seq (a UUIDv5), so it is a valid UUID.
	ActivationID string
	// Seq is the workflow-wide step counter value for this run. Every node run (not just TASK)
	// consumes the next value, so a TASK node's Seq need not be contiguous with the previous TASK
	// node's, but it never repeats or goes backwards. Hosts use it to order writes so a late write
	// from an earlier step can be told apart from the current one.
	Seq int64
	// TaskTemplateID identifies the specific type of external work/script the task executor should run.
	TaskTemplateID string
	// Inputs contains the specific subset of WorkflowVariables mapped to this task's requirements.
	Inputs map[string]any
	// CaseID is the case the workflow belongs to (see VarCaseID). It is the same at every level
	// of nesting, so it names the case of a task in a deeply nested child, which WorkflowID
	// alone does not.
	CaseID string
	// ManifestVersion is the artifact manifest version to resolve TaskTemplateID and everything
	// it leads to through (see VarManifestVersion). 0 if the host started the workflow without
	// one.
	ManifestVersion int
}

// DefinitionHandler returns the workflow definition templateID names in artifact manifest
// manifestVersion (see VarManifestVersion). The engine calls it when a SPLIT_TASK node fans out.
type DefinitionHandler func(manifestVersion int, templateID string) (WorkflowDefinition, error)

// AdminParkPayload carries the context of a node parking in NodeStatusAwaitingAdmin, delivered
// to an AdminParkHandler so the host application can decide how to surface the event — log it,
// emit a metric, persist it, page someone, etc. The engine itself takes no position on that; see
// AdminParkHandler.
type AdminParkPayload struct {
	// WorkflowID is the unique identifier for the workflow execution that parked.
	WorkflowID string
	// RunID is the unique identifier for this specific execution attempt.
	RunID string
	// CaseID is the case the parked workflow belongs to (see VarCaseID).
	CaseID string
	// ManifestVersion is the artifact manifest version the parked workflow resolves its
	// templates through (see VarManifestVersion), so a handler that shows or checks the
	// parked node's template uses the flow's own version. 0 if the host set none.
	ManifestVersion int
	// NodeID is the ID of the graph node that parked. It names the definition, not this one run of
	// it; see ActivationID for a run.
	NodeID string
	// ActivationID identifies this specific run of the node — the same value NodeInfo.ActivationID
	// held at the moment it parked. A resolution must echo it back (AdminResolutionSignal.ActivationID)
	// to be matched to this parking rather than some other one, including an earlier parking of the
	// same NodeID (a retry or loop revisit mints a new ActivationID each time it parks).
	ActivationID string
	// Seq is the workflow-wide step counter value for this run of the parked node (NodeInfo.Seq).
	// Hosts use it to order a park notification against later step claims so a late notification
	// cannot overwrite a step that started after the park was resolved.
	Seq int64
	// NodeType is the type of the node that parked (TASK, GATEWAY, etc.).
	NodeType string
	// TaskTemplateID identifies the task template the parked node was running. Empty for
	// non-TASK nodes (e.g. a GATEWAY parked on "no matching conditions").
	TaskTemplateID string
	// Cause is the error message that caused the node to park (NodeInfo.LastError).
	Cause string
	// ParkCategory says why the node parked (see NodeInfo.ParkCategory).
	ParkCategory ParkCategory
	// InputMapping and OutputMapping are the node's mappings from its definition, carried over
	// from NodeInfo.InputMapping/OutputMapping so a handler can report which workflow variable a
	// RETRY reads and which a COMPLETE patch should write, without querying the workflow itself.
	InputMapping  map[string]string
	OutputMapping map[string]string
	// CachedTaskResult holds the Activity's raw result if it had already completed before the
	// node parked (see NodeInfo.CachedTaskResult) — nil if execution never reached that point.
	CachedTaskResult map[string]any
}

// NodeStatus represents the status of a specific workflow node.
type NodeStatus string

// Node status constants.
const (
	NodeStatusNotStarted    NodeStatus = "NOT_STARTED"
	NodeStatusRunning       NodeStatus = "RUNNING"
	NodeStatusCompleted     NodeStatus = "COMPLETED"
	NodeStatusFailed        NodeStatus = "FAILED"
	NodeStatusAwaitingAdmin NodeStatus = "AWAITING_ADMIN"
)

// NodeInfo holds information about the state of one of the nodes in the workflow.
type NodeInfo struct {
	// ID is the node's ID in the workflow definition (Node.ID). It names the definition, not one
	// run of it; see ActivationID for a run.
	ID             string      `json:"id"`
	CreatedAt      time.Time   `json:"createdAt"`                  // Timestamp of node creation
	StartedAt      time.Time   `json:"startedAt,omitempty"`        // Timestamp when the current run of this node started
	UpdatedAt      time.Time   `json:"updatedAt"`                  // Timestamp of last node update
	Type           NodeType    `json:"type"`                       // Type of the node.
	GatewayType    GatewayType `json:"gateway_type,omitempty"`     // See Gateway Types constants
	TaskTemplateID string      `json:"task_template_id,omitempty"` // Identifier for the task template to run
	Status         NodeStatus  `json:"status"`                     // Status of the node

	// ActivationID and Seq identify the most recent run of this node, of any type (see
	// TaskPayload.ActivationID and TaskPayload.Seq, which name the same values for a TASK node
	// specifically). Empty and zero until the node first runs. A node that is revisited gets a new
	// ActivationID and a higher Seq each time; these always describe the latest run.
	ActivationID string `json:"step_id,omitempty"`
	Seq          int64  `json:"seq,omitempty"`

	// TODO: LastError, ParkCategory, InputMapping, OutputMapping and CachedTaskResult are all
	// context for a parked node. Group them into one nested struct (e.g. NodeInfo.Park) instead of
	// growing NodeInfo with flat fields.

	// LastError holds the error that caused the node to enter NodeStatusAwaitingAdmin
	// (or the terminal error if it was ultimately aborted). Cleared on successful resolution.
	LastError string `json:"last_error,omitempty"`
	// ParkCategory says why the node is parked. Set together with LastError; cleared on resolution.
	ParkCategory ParkCategory `json:"park_category,omitempty"`
	// InputMapping and OutputMapping are the node's mappings from its definition (workflow variable
	// -> task input, task result -> workflow variable), so an admin can see which variables a
	// RETRY reads and which a COMPLETE should write. Set together with LastError, only while the
	// node is parked (not on every node); cleared on resolution.
	InputMapping  map[string]string `json:"input_mapping,omitempty"`
	OutputMapping map[string]string `json:"output_mapping,omitempty"`
	// CachedTaskResult holds the most recent raw Activity result for a TASK node, set right
	// after the Activity succeeds and cleared once the node fully completes. It is purely
	// informational: if a node parks with this populated, the Activity has already run, so
	// an admin should prefer AdminActionComplete over AdminActionRetry to avoid re-running it.
	CachedTaskResult map[string]any `json:"cached_task_result,omitempty"`

	// ChildWorkflowIDs lists the workflow IDs of any child GraphInterpreterWorkflow executions
	// spawned by this node (SPLIT_TASK, BATCH_SPLIT, or PARALLEL_SPLIT). It is set once, at
	// spawn time, and is not derived from the children's current status — so an ID remains
	// listed here even after that child workflow completes. A caller can query each ID with the
	// same GetStatus query used on this workflow to walk the execution tree to arbitrary depth.
	ChildWorkflowIDs []string `json:"child_workflow_ids,omitempty"`
}

// WorkflowInstance holds the dynamic runtime state of the workflow execution.
// This struct is returned by the GetStatus query and represents a deterministic
// snapshot of the engine's memory at a given point in time.
type WorkflowInstance struct {
	// ID is the unique ID for this instance of the workflow.
	ID string `json:"id"`
	// Status represents the current execution state.
	Status ExecutionStatus `json:"status"`
	// WorkflowVariables holds the shared, dynamic business data passed between nodes.
	WorkflowVariables map[string]any `json:"workflow_variables"`
	// AuditTrail is a chronologically ordered log of events, milestones, or external signals.
	AuditTrail []string             `json:"audit_trail"`
	NodeInfo   map[string]*NodeInfo `json:"node_states"`
	// Edges contains the workflow graph connections from the workflow definition.
	Edges []Edge `json:"edges"`
}

// UpdateEvent allows the task executor to send asynchronous signals
// into a running workflow (e.g., while a task is active).
type UpdateEvent struct {
	// EventType categorizes the signal (e.g., "AUDIT", "PROGRESS_UPDATE", "UI_HINT")
	// so the workflow knows how to route the data internally.
	EventType string `json:"eventType"`
	// NodeID is the ID of the graph node being updated.
	NodeID string `json:"nodeID"`
	// Payload contains the contextual data for the event (e.g., percentage complete, or audit text).
	Payload map[string]any `json:"payload,omitempty"`
}

// TaskActivationHandler is invoked by the engine whenever the workflow reaches a "TASK" node.
// The handler must support two execution paths:
//
// 1. Synchronous Execution:
//   - If the work completes immediately, return a nil error and a map containing the output variables.
//   - The workflow immediately consumes these outputs and proceeds to the next node.
//
// 2. Asynchronous Execution:
//   - If the work is long-running (e.g. awaits external API callback, human UI interaction, etc.),
//     return a nil map and an ErrResultPending error.
//   - The Activity ends, and the node waits in the workflow, for as long as it takes, until the host
//     application calls Manager.CompleteActivation() with the matching workflow, run, and step IDs.
//
// ctx is the Activity's: it carries the attempt's deadline (taskActivityTimeout), and is cancelled
// when the attempt times out, so a call made with it doesn't outlive the attempt.
type TaskActivationHandler func(ctx context.Context, payload TaskPayload) (map[string]any, error)

// WorkflowCompletion is what the engine reports when a top-level workflow reaches its END node.
type WorkflowCompletion struct {
	// WorkflowID is the ID of the workflow that completed.
	WorkflowID string
	// Seq is the workflow's step counter taken for the END node's own run, so higher than every
	// other node's Seq in this workflow. A host that orders its writes by Seq uses it to write the
	// completion so a late write from any earlier step matches nothing.
	Seq int64
	// DefinitionID is the workflow definition ID (WorkflowDefinition.ID).
	DefinitionID string
	// EndNodeID is the specific END node ID (Node.ID) that execution reached.
	EndNodeID string
	// FinalVariables is the workflow's accumulated variables.
	FinalVariables map[string]any
}

// WorkflowCompletionHandler is invoked when the generic DAG workflow successfully reaches an "End" node,
// providing the final, accumulated state of the workflow variables. It may be invoked more than once
// for the same workflow (Temporal retries the Activity), so it must be idempotent. ctx is the
// Activity's, with the attempt's deadline.
type WorkflowCompletionHandler func(ctx context.Context, completion WorkflowCompletion) error

// AdminParkHandler is invoked once every time a node parks in NodeStatusAwaitingAdmin —
// including a re-park after a failed AdminActionRetry, since that's newly actionable
// information. It hands the host application full control over how to surface the event (log,
// metric, DB write, page, etc.); the engine itself does not prescribe a mechanism. Registering
// one is optional — a nil handler (the default) means the engine takes no notification action
// at all, and parking still proceeds correctly either way. A handler error is recorded on the
// workflow's own AuditTrail but never blocks the park or the admin resolution flow.
type AdminParkHandler func(AdminParkPayload) error

// Manager acts as the bridge between the external host application and the underlying
// execution engine. It handles workflow lifecycles, external task routing,
// and state queries.
type Manager interface {
	// StartWorkflow starts a workflow using the provided ID.
	// The WorkflowDefinition defines the structure of the workflow graph (nodes and edges).
	// initialWorkflowVariables sets the starting state for the graph's
	// data payload. Returns an error if submission fails.
	StartWorkflow(ctx context.Context, ID string, def WorkflowDefinition, initialWorkflowVariables map[string]any) error

	// CompleteActivation is called by the external system to resume a paused workflow node.
	// It routes the output data back into the specific workflow's WorkflowVariables using the
	// workflowID and activationID (TaskPayload.ActivationID) that were originally emitted via the
	// TaskActivationHandler. runID may be empty to address the workflow's current run. It fails with
	// ErrActivationNotPending if that step is not waiting, so a call for a step that has already
	// completed, or that never existed, is rejected rather than applied to whichever step is active
	// now. Of several calls for the same step, exactly one succeeds.
	CompleteActivation(ctx context.Context, workflowID, runID, activationID string, output map[string]any) error

	// TaskUpdate is used to send an update about the task to the workflow.
	// This is typically used to append messages to the workflow's internal state or update
	// UI with hints, progress updates, or audit trail messages.
	// It does not advance the graph's execution state.
	TaskUpdate(ctx context.Context, workflowID, runID string, update UpdateEvent) error

	// GetStatus retrieves a running workflow's in-memory state (the WorkflowInstance), including
	// current variables, and audit trails. Returns ErrWorkflowNotFound if there is no queryable
	// current execution for workflowID — see ErrWorkflowNotFound's doc for what that covers.
	GetStatus(ctx context.Context, workflowID string) (*WorkflowInstance, error)
}

// AdminInterventionResolver is implemented by managers that support resolving a node parked
// in NodeStatusAwaitingAdmin. It is kept separate from Manager so that existing Manager
// implementations (e.g. test doubles) aren't forced to implement it. Callers that want this
// capability can type-assert: if r, ok := mgr.(AdminInterventionResolver); ok { ... }.
type AdminInterventionResolver interface {
	// ResolveAdminIntervention sends an admin's resolution decision to a node that is
	// currently parked in NodeStatusAwaitingAdmin. workflowID/runID address the execution, and
	// resolution.ActivationID picks the parking within it: it must echo AdminParkPayload.ActivationID
	// (or NodeInfo.ActivationID from GetStatus) for the current park, or the signal is dropped.
	// resolution.NodeID is for display only. A nil return means the signal was delivered, not that
	// it matched a parked node.
	ResolveAdminIntervention(ctx context.Context, workflowID, runID string, resolution AdminResolutionSignal) error
}

// ForcedParkErrorType is the error type of the failure ForceParkActivation completes a step with.
// It shows in the parked node's LastError.
const ForcedParkErrorType = "AdminForcedPark"

// ActivationParker is implemented by managers that can park a node that is waiting on its step, for
// a node that is healthy but must be overridden by an admin. Like AdminInterventionResolver it is
// kept separate from Manager; callers type-assert for it.
type ActivationParker interface {
	// ForceParkActivation fails the waiting step activationID of workflowID with an error of type
	// ForcedParkErrorType, so the TASK node waiting on it parks in NodeStatusAwaitingAdmin with
	// ParkCategoryAdminForced and can be resolved like any parked node. runID may be empty to
	// address the workflow's current run. It returns an error wrapping ErrActivationNotPending if
	// that step is not waiting.
	//
	// It only fails the step: whatever the step was waiting on, such as a task workflow, is still
	// running and is the caller's to stop.
	ForceParkActivation(ctx context.Context, workflowID, runID, activationID, reason string) error
}

// WorkflowTerminator is implemented by managers that can stop a running workflow outright. Like
// AdminInterventionResolver it is kept separate from Manager; callers type-assert for it.
type WorkflowTerminator interface {
	// TerminateWorkflow stops workflowID immediately and runs nothing further of it: no node
	// completes, and a workflow that is a task's never reports its completion. runID may be empty to
	// address the current run. It returns an error wrapping ErrWorkflowNotFound if there is no
	// running execution to stop, including one that has already closed.
	TerminateWorkflow(ctx context.Context, workflowID, runID, reason string) error
}

// TemporalManager extends the Manager interface with worker control methods.
type TemporalManager interface {
	Manager

	// RegisterDefinitionHandler registers the handler function for fetching sub-workflow definitions.
	RegisterDefinitionHandler(handler DefinitionHandler)

	// RegisterAdminParkHandler registers the handler invoked whenever a node parks for admin
	// intervention. Optional — see AdminParkHandler's doc for what a nil/unregistered handler
	// means.
	RegisterAdminParkHandler(handler AdminParkHandler)

	// StartWorker connects the internal Temporal Worker to the Temporal Server and
	// begins polling the task queue for workflow and activity tasks.
	StartWorker() error

	// StopWorker gracefully shuts down the internal Temporal Worker, stopping it from
	// pulling new tasks while allowing currently executing tasks to finish.
	StopWorker()
}

type temporalManagerImpl struct {
	temporalClient client.Client
	worker         worker.Worker
	namespace      string
	taskQueue      string
	activities     *Activities
	observer       LifecycleObserver
}

// NewTemporalManager creates a new instance of TemporalManager.
//
// namespace must be the namespace c was dialed with. client.Client does not expose it.
func NewTemporalManager(
	c client.Client,
	namespace string,
	taskQueue string,
	taskHandler TaskActivationHandler,
	completionHandler WorkflowCompletionHandler,
	opts ...ManagerOption,
) TemporalManager {
	if strings.TrimSpace(namespace) == "" {
		panic("namespace must not be empty")
	}
	if strings.TrimSpace(taskQueue) == "" {
		panic("taskQueue must not be empty")
	}

	m := &temporalManagerImpl{
		temporalClient: c,
		namespace:      namespace,
		taskQueue:      taskQueue,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}

	w := worker.New(c, taskQueue, worker.Options{})

	w.RegisterWorkflowWithOptions(m.runWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})

	acts := &Activities{
		ExecuteTaskActivityHandler:       taskHandler,
		WorkflowCompletedActivityHandler: completionHandler,
	}
	w.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
	w.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	w.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})
	w.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})

	m.worker = w
	m.activities = acts
	slog.Info("temporal manager initialized", "namespace", namespace, "task_queue", taskQueue)
	return m
}

func (m *temporalManagerImpl) runWorkflow(ctx workflow.Context, def WorkflowDefinition, initialWorkflowVariables map[string]any) (*WorkflowInstance, error) {
	return runGraphInterpreter(ctx, def, initialWorkflowVariables, m.observer)
}

func (m *temporalManagerImpl) RegisterDefinitionHandler(handler DefinitionHandler) {
	m.activities.FetchWorkflowDefinitionHandler = handler
}

func (m *temporalManagerImpl) RegisterAdminParkHandler(handler AdminParkHandler) {
	m.activities.AdminParkHandler = handler
}

func (m *temporalManagerImpl) StartWorkflow(ctx context.Context, ID string, def WorkflowDefinition, initialWorkflowVariables map[string]any) error {
	opts := client.StartWorkflowOptions{
		ID:        ID,
		TaskQueue: m.taskQueue,
		// A caller that retries starting a workflow (e.g. a Temporal Activity retrying StartWorkflow
		// for a child that already started) attaches to the existing run instead of erroring. This
		// is already the SDK's default (the zero value); set explicitly so that's a documented
		// choice here, not an unstated default a future change could flip by accident.
		WorkflowExecutionErrorWhenAlreadyStarted: false,
	}

	_, err := m.temporalClient.ExecuteWorkflow(ctx, opts, "GraphInterpreterWorkflow", def, initialWorkflowVariables)
	if err != nil {
		return fmt.Errorf("failed to execute workflow: %w", err)
	}

	return nil
}

// CompleteActivation delivers a suspended step's output to the workflow waiting on it, as the
// workflow's CompleteActivation Update (see registerCompletionHandler), and waits for the workflow
// to accept it. A step that isn't waiting, or a workflow that has ended or doesn't exist, is
// ErrActivationNotPending.
//
// The Update gets no ID of its own: Temporal would answer a second Update with the same ID with the
// first one's result, so a duplicate completion would succeed instead of being rejected.
func (m *temporalManagerImpl) CompleteActivation(ctx context.Context, workflowID, runID, activationID string, output map[string]any) error {
	return m.updatePendingActivation(ctx, workflowID, runID, completeActivationUpdate, activationID, output)
}

// ForceParkActivation fails a suspended step through the workflow's ForceParkActivation Update (see
// registerCompletionHandler), so the node waiting on it parks in NodeStatusAwaitingAdmin with
// ParkCategoryAdminForced. A step that isn't waiting, or a workflow that has ended or doesn't
// exist, is ErrActivationNotPending.
func (m *temporalManagerImpl) ForceParkActivation(ctx context.Context, workflowID, runID, activationID, reason string) error {
	return m.updatePendingActivation(ctx, workflowID, runID, forceParkActivationUpdate, activationID, reason)
}

func (m *temporalManagerImpl) updatePendingActivation(ctx context.Context, workflowID, runID, updateName string, args ...any) error {
	handle, err := m.temporalClient.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   workflowID,
		RunID:        runID,
		UpdateName:   updateName,
		Args:         args,
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err == nil {
		err = handle.Get(ctx, nil)
	}
	if isActivationNotPending(err) {
		return fmt.Errorf("%w: %w", ErrActivationNotPending, err)
	}
	return err
}

func (m *temporalManagerImpl) TerminateWorkflow(ctx context.Context, workflowID, runID, reason string) error {
	err := m.temporalClient.TerminateWorkflow(ctx, workflowID, runID, reason)
	var notFound *serviceerror.NotFound
	if errors.As(err, &notFound) {
		return fmt.Errorf("%w: %w", ErrWorkflowNotFound, err)
	}
	return err
}

// isActivationNotPending reports whether err is the workflow rejecting a completion or force-park
// for a step that isn't waiting, or the workflow having ended or never existed.
func isActivationNotPending(err error) bool {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) && appErr.Type() == activationNotPendingErrorType {
		return true
	}
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound)
}

func (m *temporalManagerImpl) TaskUpdate(ctx context.Context, workflowID, runID string, event UpdateEvent) error {
	return m.temporalClient.SignalWorkflow(ctx, workflowID, runID, "TaskUpdateSignal", event)
}

func (m *temporalManagerImpl) ResolveAdminIntervention(ctx context.Context, workflowID, runID string, resolution AdminResolutionSignal) error {
	return m.temporalClient.SignalWorkflow(ctx, workflowID, runID, AdminResolutionSignalName, resolution)
}

func (m *temporalManagerImpl) GetStatus(ctx context.Context, workflowID string) (*WorkflowInstance, error) {
	val, err := m.temporalClient.QueryWorkflow(ctx, workflowID, "", "GetStatus")
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return nil, fmt.Errorf("%w: %w", ErrWorkflowNotFound, err)
		}
		return nil, err
	}

	var instance WorkflowInstance
	if err := val.Get(&instance); err != nil {
		return nil, err
	}

	return &instance, nil
}

func (m *temporalManagerImpl) StartWorker() error {
	if err := m.worker.Start(); err != nil {
		return err
	}
	slog.Info("temporal worker started", "task_queue", m.taskQueue)
	return nil
}

func (m *temporalManagerImpl) StopWorker() {
	m.worker.Stop()
	slog.Info("temporal worker stopped", "task_queue", m.taskQueue)
}
