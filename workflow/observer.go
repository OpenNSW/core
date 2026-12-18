// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package engine

import "time"

// ExecutionKind describes how a GraphInterpreterWorkflow execution relates to the
// workflow definition that owns it.
type ExecutionKind string

const (
	// ExecutionKindTopLevel is a workflow started directly via Manager.StartWorkflow.
	ExecutionKindTopLevel ExecutionKind = "top_level"
	// ExecutionKindSplitChild is a child workflow spawned by a SPLIT_TASK node running a
	// real WorkflowDefinition template (e.g. a fanned-out sub-workflow).
	ExecutionKindSplitChild ExecutionKind = "split_child"
	// ExecutionKindInlineSubgraph is a synthetic child workflow extracted from a parent
	// workflow by BATCH_SPLIT or PARALLEL_SPLIT (wrapped in _batch_start / _batch_end).
	ExecutionKindInlineSubgraph ExecutionKind = "inline_subgraph"
)

// LifecycleEventKind identifies the type of workflow or node transition reported to a
// LifecycleObserver.
type LifecycleEventKind string

const (
	// EventWorkflowStarted is emitted once when GraphInterpreterWorkflow begins executing
	// its START node.
	EventWorkflowStarted LifecycleEventKind = "workflow_started"
	// EventWorkflowCompleted is emitted once when GraphInterpreterWorkflow finishes with
	// StatusCompleted. NodeID carries the specific END node ID reached, or is empty if the
	// graph terminated at a non-END node with no outgoing edges.
	EventWorkflowCompleted LifecycleEventKind = "workflow_completed"
	// EventWorkflowFailed is emitted when GraphInterpreterWorkflow exits with an error
	// (validation error, cancellation, or admin abort).
	EventWorkflowFailed LifecycleEventKind = "workflow_failed"
	// EventNodeStarted is emitted whenever a node run begins (both initial entry and
	// AdminActionRetry), carrying the fresh ActivationID and Seq minted for that run.
	EventNodeStarted LifecycleEventKind = "node_started"
	// EventNodeCompleted is emitted whenever any node transitions to NodeStatusCompleted,
	// including nodes resolved via AdminActionComplete.
	EventNodeCompleted LifecycleEventKind = "node_completed"
	// EventNodeParked is emitted when a node enters NodeStatusAwaitingAdmin.
	EventNodeParked LifecycleEventKind = "node_parked"
	// EventNodeAdminResolved is emitted when a parked node receives an admin resolution
	// action (RETRY, COMPLETE, or ABORT). Duration carries the time spent parked.
	EventNodeAdminResolved LifecycleEventKind = "node_admin_resolved"
)

// Lifecycle outcomes reported on LifecycleEvent.Outcome.
const (
	OutcomeCompleted      = "completed"
	OutcomeAdminCompleted = "admin_completed"
	OutcomeFailed         = "failed"
	OutcomeAborted        = "aborted"
	OutcomeRetried        = "retried"
)

// LifecycleEvent carries structured context for a workflow or node lifecycle transition.
//
// Fields are grouped by cardinality: metric adapters should only attach the bounded
// definition/node fields as metric labels and never attach WorkflowID, RunID, CaseID,
// ActivationID, or Seq.
type LifecycleEvent struct {
	Kind          LifecycleEventKind
	ExecutionKind ExecutionKind

	// Low-cardinality identifiers (safe as metric attributes).
	DefinitionID   string
	NodeID         string
	NodeType       NodeType
	GatewayType    GatewayType
	TaskTemplateID string
	Outcome        string
	ParkCategory   ParkCategory
	Duration       time.Duration

	// High-cardinality execution identifiers (for logs/traces/custom sinks only).
	WorkflowID      string
	RunID           string
	CaseID          string
	ActivationID    string
	Seq             int64
	ManifestVersion int
}

// LifecycleObserver receives workflow and node lifecycle events from the engine.
//
// The engine guards every call with !workflow.IsReplaying(ctx) so replays do not
// re-emit past events. Observers run synchronously on the workflow goroutine and must
// be fast, non-blocking, and in-memory only (e.g. updating counters/histograms or
// writing structured logs) — never perform network or database I/O inside an observer.
type LifecycleObserver func(LifecycleEvent)

// ManagerOption configures optional behavior on NewTemporalManager.
type ManagerOption func(*temporalManagerImpl)

// WithLifecycleObserver registers an optional replay-safe observer for workflow and
// node lifecycle events on the Temporal worker owned by NewTemporalManager.
func WithLifecycleObserver(observer LifecycleObserver) ManagerOption {
	return func(m *temporalManagerImpl) {
		m.observer = observer
	}
}
