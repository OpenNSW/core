// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

type recordedEvents struct {
	mu     sync.Mutex
	events []LifecycleEvent
}

func (r *recordedEvents) observe(ev LifecycleEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recordedEvents) all() []LifecycleEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]LifecycleEvent, len(r.events))
	copy(out, r.events)
	return out
}

func (r *recordedEvents) byKind(kind LifecycleEventKind) []LifecycleEvent {
	var out []LifecycleEvent
	for _, ev := range r.all() {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func newObservedEnv(t *testing.T, rec *recordedEvents) (*testsuite.WorkflowTestSuite, *testsuite.TestWorkflowEnvironment) {
	t.Helper()
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(
		func(ctx workflow.Context, def WorkflowDefinition, vars map[string]any) (*WorkflowInstance, error) {
			return runGraphInterpreter(ctx, def, vars, rec.observe)
		},
		workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"},
	)
	return &s, env
}

func TestLifecycleObserver_TopLevelWithMultipleEndNodes(t *testing.T) {
	def := WorkflowDefinition{
		ID: "approval_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{ID: "review", Type: NodeTypeTask, TaskTemplateID: "document_review", OutputMapping: map[string]string{"approved": "approved"}},
			{ID: "decide", Type: NodeTypeGateway, GatewayType: GatewayTypeExclusiveSplit},
			{ID: "end_approved", Type: NodeTypeEnd},
			{ID: "end_rejected", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "review"},
			{ID: "e2", SourceID: "review", TargetID: "decide"},
			{ID: "e3", SourceID: "decide", TargetID: "end_approved", Condition: "approved == true"},
			{ID: "e4", SourceID: "decide", TargetID: "end_rejected", Condition: "approved == false"},
		},
	}

	for _, tc := range []struct {
		name        string
		approved    bool
		wantEndNode string
	}{
		{name: "approved end node", approved: true, wantEndNode: "end_approved"},
		{name: "rejected end node", approved: false, wantEndNode: "end_rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordedEvents{}
			_, env := newObservedEnv(t, rec)

			acts := &Activities{
				ExecuteTaskActivityHandler: func(_ context.Context, _ TaskPayload) (map[string]any, error) {
					return map[string]any{"approved": tc.approved}, nil
				},
				WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error {
					return nil
				},
			}
			env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
			env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})

			env.ExecuteWorkflow("GraphInterpreterWorkflow", def, map[string]any{
				VarCaseID:          "case-123",
				VarManifestVersion: 2,
			})
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())

			// Started event
			started := rec.byKind(EventWorkflowStarted)
			require.Len(t, started, 1)
			require.Equal(t, ExecutionKindTopLevel, started[0].ExecutionKind)
			require.Equal(t, "approval_flow", started[0].DefinitionID)
			require.Equal(t, "case-123", started[0].CaseID)
			require.Equal(t, 2, started[0].ManifestVersion)

			// Completed event with exact EndNodeID
			completed := rec.byKind(EventWorkflowCompleted)
			require.Len(t, completed, 1)
			require.Equal(t, ExecutionKindTopLevel, completed[0].ExecutionKind)
			require.Equal(t, "approval_flow", completed[0].DefinitionID)
			require.Equal(t, tc.wantEndNode, completed[0].NodeID)
			require.Equal(t, OutcomeCompleted, completed[0].Outcome)

			// Task node started and completed with matching ActivationID/Seq and TaskTemplateID
			var startedReview, completedReview *LifecycleEvent
			for _, ev := range rec.byKind(EventNodeStarted) {
				if ev.NodeID == "review" {
					evCopy := ev
					startedReview = &evCopy
				}
			}
			require.NotNil(t, startedReview, "expected EventNodeStarted for review task node")
			require.Equal(t, NodeTypeTask, startedReview.NodeType)
			require.Equal(t, "document_review", startedReview.TaskTemplateID)
			require.NotEmpty(t, startedReview.ActivationID)
			require.Positive(t, startedReview.Seq)

			for _, ev := range rec.byKind(EventNodeCompleted) {
				if ev.NodeID == "review" {
					evCopy := ev
					completedReview = &evCopy
				}
			}
			require.NotNil(t, completedReview, "expected EventNodeCompleted for review task node")
			require.Equal(t, NodeTypeTask, completedReview.NodeType)
			require.Equal(t, "document_review", completedReview.TaskTemplateID)
			require.Equal(t, OutcomeCompleted, completedReview.Outcome)
			require.Equal(t, startedReview.ActivationID, completedReview.ActivationID)
			require.Equal(t, startedReview.Seq, completedReview.Seq)
		})
	}
}

func TestLifecycleObserver_TimerMeasuresDeterministicDuration(t *testing.T) {
	rec := &recordedEvents{}
	_, env := newObservedEnv(t, rec)

	def := WorkflowDefinition{
		ID: "timer_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{ID: "wait", Type: NodeTypeTimer, Timer: &TimerConfig{Duration: "5m"}},
			{ID: "end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "wait"},
			{ID: "e2", SourceID: "wait", TargetID: "end"},
		},
	}

	acts := &Activities{
		WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
	}
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})

	env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var waitDur time.Duration
	for _, ev := range rec.byKind(EventNodeCompleted) {
		if ev.NodeID == "wait" {
			waitDur = ev.Duration
		}
	}
	require.GreaterOrEqual(t, waitDur, 5*time.Minute)

	completed := rec.byKind(EventWorkflowCompleted)
	require.Len(t, completed, 1)
	require.GreaterOrEqual(t, completed[0].Duration, 5*time.Minute)
}

func TestLifecycleObserver_SplitTaskChildWorkflowEmitsSplitChildKind(t *testing.T) {
	rec := &recordedEvents{}
	_, env := newObservedEnv(t, rec)

	childDef := WorkflowDefinition{
		ID: "branch_review_flow",
		Nodes: []Node{
			{ID: "branch_start", Type: NodeTypeStart},
			{ID: "branch_end_approved", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "branch_start", TargetID: "branch_end_approved"},
		},
	}

	parentDef := WorkflowDefinition{
		ID: "parent_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{
				ID:   "branch_fanout",
				Type: NodeTypeSplitTask,
				SplitTask: &SplitTaskConfig{
					Mode:          SplitModeDifferentTemplates,
					ItemsVariable: "branches",
					FailureMode:   FailureModeCollectAll,
				},
			},
			{ID: "end_done", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "branch_fanout"},
			{ID: "e2", SourceID: "branch_fanout", TargetID: "end_done"},
		},
	}

	acts := &Activities{
		FetchWorkflowDefinitionHandler: func(_ int, templateID string) (WorkflowDefinition, error) {
			require.Equal(t, "branch_review_flow", templateID)
			return childDef, nil
		},
		WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
	}
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})

	env.ExecuteWorkflow("GraphInterpreterWorkflow", parentDef, map[string]any{
		"branches": []map[string]any{
			{"template_id": "branch_review_flow", "branch_id": "branch-1", "payload": map[string]any{}},
		},
	})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var sawParentStart, sawChildStart bool
	for _, ev := range rec.byKind(EventWorkflowStarted) {
		if ev.DefinitionID == "parent_flow" && ev.ExecutionKind == ExecutionKindTopLevel {
			sawParentStart = true
		}
		if ev.DefinitionID == "branch_review_flow" && ev.ExecutionKind == ExecutionKindSplitChild {
			sawChildStart = true
		}
	}
	require.True(t, sawParentStart, "expected top-level start event")
	require.True(t, sawChildStart, "expected split_child start event for child flow")

	var sawChildComplete bool
	for _, ev := range rec.byKind(EventWorkflowCompleted) {
		if ev.DefinitionID == "branch_review_flow" {
			sawChildComplete = true
			require.Equal(t, ExecutionKindSplitChild, ev.ExecutionKind)
			require.Equal(t, "branch_end_approved", ev.NodeID)
		}
	}
	require.True(t, sawChildComplete, "expected split_child completion event with branch_end_approved")
}

func TestLifecycleObserver_BatchInlineSubgraphKeepsRootDefID(t *testing.T) {
	rec := &recordedEvents{}
	_, env := newObservedEnv(t, rec)

	def := WorkflowDefinition{
		ID: "inspection_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{ID: "split", Type: NodeTypeGateway, GatewayType: GatewayTypeBatchSplit, BatchGateway: &BatchGatewayConfig{ItemsVariable: "items"}},
			{ID: "inspect", Type: NodeTypeTask, TaskTemplateID: "lab_inspect"},
			{ID: "join", Type: NodeTypeGateway, GatewayType: GatewayTypeBatchJoin, BatchJoin: &BatchJoinConfig{GatewayNodeID: "split", ItemsVariable: "items"}},
			{ID: "end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "split"},
			{ID: "e2", SourceID: "split", TargetID: "inspect", Condition: "true"},
			{ID: "e3", SourceID: "inspect", TargetID: "join"},
			{ID: "e4", SourceID: "join", TargetID: "end"},
		},
	}

	acts := &Activities{
		ExecuteTaskActivityHandler: func(_ context.Context, _ TaskPayload) (map[string]any, error) {
			return map[string]any{}, nil
		},
		WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
	}
	env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})

	env.ExecuteWorkflow("GraphInterpreterWorkflow", def, map[string]any{
		"items": []map[string]any{{"id": "item-1"}},
	})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var sawInlineStart, sawInspectNode bool
	for _, ev := range rec.all() {
		if ev.Kind == EventWorkflowStarted && ev.ExecutionKind == ExecutionKindInlineSubgraph {
			sawInlineStart = true
			require.Equal(t, "inspection_flow", ev.DefinitionID)
		}
		if ev.Kind == EventNodeCompleted && ev.NodeID == "inspect" {
			sawInspectNode = true
			require.Equal(t, ExecutionKindInlineSubgraph, ev.ExecutionKind)
			require.Equal(t, "inspection_flow", ev.DefinitionID)
			require.Equal(t, "lab_inspect", ev.TaskTemplateID)
		}
	}
	require.True(t, sawInlineStart, "expected inline_subgraph execution kind on batch branch")
	require.True(t, sawInspectNode, "expected inspect node to carry parent DefinitionID")
}

func TestLifecycleObserver_AdminParkAndResolutions(t *testing.T) {
	t.Run("admin complete emits parked, resolved, and admin_completed", func(t *testing.T) {
		rec := &recordedEvents{}
		_, env := newObservedEnv(t, rec)

		def := WorkflowDefinition{
			ID: "park_complete_flow",
			Nodes: []Node{
				{ID: "start", Type: NodeTypeStart},
				{ID: "failing_step", Type: NodeTypeTask, TaskTemplateID: "bad_tpl"},
				{ID: "end", Type: NodeTypeEnd},
			},
			Edges: []Edge{
				{ID: "e1", SourceID: "start", TargetID: "failing_step"},
				{ID: "e2", SourceID: "failing_step", TargetID: "end"},
			},
		}

		var parkedActivation string
		acts := &Activities{
			ExecuteTaskActivityHandler: func(_ context.Context, p TaskPayload) (map[string]any, error) {
				parkedActivation = p.ActivationID
				return nil, temporal.NewNonRetryableApplicationError("boom", "Fatal", nil)
			},
			WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
		}
		env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
		env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
		env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
		env.OnActivity("AdminParkActivity", mock.Anything, mock.Anything).Return(nil).Maybe()

		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(AdminResolutionSignalName, AdminResolutionSignal{
				NodeID:       "failing_step",
				ActivationID: parkedActivation,
				Action:       AdminActionComplete,
				Reason:       "override",
			})
		}, time.Minute)

		env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())

		parked := rec.byKind(EventNodeParked)
		require.Len(t, parked, 1)
		require.Equal(t, "failing_step", parked[0].NodeID)
		require.Equal(t, ParkCategoryTaskFailure, parked[0].ParkCategory)

		resolved := rec.byKind(EventNodeAdminResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, OutcomeAdminCompleted, resolved[0].Outcome)
		require.GreaterOrEqual(t, resolved[0].Duration, time.Minute)

		var sawAdminComplete bool
		for _, ev := range rec.byKind(EventNodeCompleted) {
			if ev.NodeID == "failing_step" && ev.Outcome == OutcomeAdminCompleted {
				sawAdminComplete = true
			}
		}
		require.True(t, sawAdminComplete, "expected failing_step completed with OutcomeAdminCompleted")
	})

	t.Run("admin abort emits workflow failed with OutcomeAborted", func(t *testing.T) {
		rec := &recordedEvents{}
		_, env := newObservedEnv(t, rec)

		def := WorkflowDefinition{
			ID: "park_abort_flow",
			Nodes: []Node{
				{ID: "start", Type: NodeTypeStart},
				{ID: "failing_step", Type: NodeTypeTask, TaskTemplateID: "bad_tpl"},
				{ID: "end", Type: NodeTypeEnd},
			},
			Edges: []Edge{
				{ID: "e1", SourceID: "start", TargetID: "failing_step"},
				{ID: "e2", SourceID: "failing_step", TargetID: "end"},
			},
		}

		var parkedActivation string
		acts := &Activities{
			ExecuteTaskActivityHandler: func(_ context.Context, p TaskPayload) (map[string]any, error) {
				parkedActivation = p.ActivationID
				return nil, temporal.NewNonRetryableApplicationError("boom", "Fatal", nil)
			},
		}
		env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
		env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
		env.OnActivity("AdminParkActivity", mock.Anything, mock.Anything).Return(nil).Maybe()

		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(AdminResolutionSignalName, AdminResolutionSignal{
				NodeID:       "failing_step",
				ActivationID: parkedActivation,
				Action:       AdminActionAbort,
				Reason:       "cancel",
			})
		}, time.Minute)

		env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
		require.True(t, env.IsWorkflowCompleted())
		require.Error(t, env.GetWorkflowError())

		failed := rec.byKind(EventWorkflowFailed)
		require.Len(t, failed, 1)
		require.Equal(t, OutcomeAborted, failed[0].Outcome)
		require.Equal(t, "park_abort_flow", failed[0].DefinitionID)
	})

	t.Run("admin retry emits retried and a fresh node_started with new activation", func(t *testing.T) {
		rec := &recordedEvents{}
		_, env := newObservedEnv(t, rec)

		def := WorkflowDefinition{
			ID: "park_retry_flow",
			Nodes: []Node{
				{ID: "start", Type: NodeTypeStart},
				{ID: "flaky_step", Type: NodeTypeTask, TaskTemplateID: "flaky_tpl"},
				{ID: "end", Type: NodeTypeEnd},
			},
			Edges: []Edge{
				{ID: "e1", SourceID: "start", TargetID: "flaky_step"},
				{ID: "e2", SourceID: "flaky_step", TargetID: "end"},
			},
		}

		var attempts int
		var parkedActivation string
		acts := &Activities{
			ExecuteTaskActivityHandler: func(_ context.Context, p TaskPayload) (map[string]any, error) {
				attempts++
				if attempts == 1 {
					parkedActivation = p.ActivationID
					return nil, temporal.NewNonRetryableApplicationError("transient", "Fatal", nil)
				}
				return map[string]any{"ok": true}, nil
			},
			WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
		}
		env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
		env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
		env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
		env.OnActivity("AdminParkActivity", mock.Anything, mock.Anything).Return(nil).Maybe()

		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(AdminResolutionSignalName, AdminResolutionSignal{
				NodeID:       "flaky_step",
				ActivationID: parkedActivation,
				Action:       AdminActionRetry,
				Reason:       "retry after fix",
			})
		}, time.Minute)

		env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())

		var flakyStarts []LifecycleEvent
		for _, ev := range rec.byKind(EventNodeStarted) {
			if ev.NodeID == "flaky_step" {
				flakyStarts = append(flakyStarts, ev)
			}
		}
		require.Len(t, flakyStarts, 2, "expected initial and retry node_started events")
		require.NotEqual(t, flakyStarts[0].ActivationID, flakyStarts[1].ActivationID)
		require.Greater(t, flakyStarts[1].Seq, flakyStarts[0].Seq)

		resolved := rec.byKind(EventNodeAdminResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, OutcomeRetried, resolved[0].Outcome)
		require.GreaterOrEqual(t, resolved[0].Duration, time.Minute)
	})

	t.Run("cancellation while parked emits workflow_failed with OutcomeFailed not aborted", func(t *testing.T) {
		rec := &recordedEvents{}
		_, env := newObservedEnv(t, rec)

		def := WorkflowDefinition{
			ID: "park_cancel_flow",
			Nodes: []Node{
				{ID: "start", Type: NodeTypeStart},
				{ID: "failing_step", Type: NodeTypeTask, TaskTemplateID: "bad_tpl"},
				{ID: "end", Type: NodeTypeEnd},
			},
			Edges: []Edge{
				{ID: "e1", SourceID: "start", TargetID: "failing_step"},
				{ID: "e2", SourceID: "failing_step", TargetID: "end"},
			},
		}

		acts := &Activities{
			ExecuteTaskActivityHandler: func(_ context.Context, _ TaskPayload) (map[string]any, error) {
				return nil, temporal.NewNonRetryableApplicationError("boom", "Fatal", nil)
			},
		}
		env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
		env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
		env.OnActivity("AdminParkActivity", mock.Anything, mock.Anything).Return(nil).Maybe()

		env.RegisterDelayedCallback(func() {
			env.CancelWorkflow()
		}, time.Minute)

		env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
		require.True(t, env.IsWorkflowCompleted())
		require.Error(t, env.GetWorkflowError())

		failed := rec.byKind(EventWorkflowFailed)
		require.Len(t, failed, 1)
		require.Equal(t, OutcomeFailed, failed[0].Outcome)
		require.Empty(t, rec.byKind(EventNodeAdminResolved))
	})

	t.Run("rejected gateway complete does not emit duplicate node_parked", func(t *testing.T) {
		rec := &recordedEvents{}
		_, env := newObservedEnv(t, rec)

		def := WorkflowDefinition{
			ID: "park_gateway_flow",
			Nodes: []Node{
				{ID: "start", Type: NodeTypeStart},
				{ID: "decide", Type: NodeTypeGateway, GatewayType: GatewayTypeExclusiveSplit},
				{ID: "end", Type: NodeTypeEnd},
			},
			Edges: []Edge{
				{ID: "e1", SourceID: "start", TargetID: "decide"},
				{ID: "e2", SourceID: "decide", TargetID: "end", Condition: "ready == true"},
			},
		}

		acts := &Activities{
			WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
		}
		env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
		env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
		env.OnActivity("AdminParkActivity", mock.Anything, mock.Anything).Return(nil).Maybe()

		var gatewayActivation string
		env.RegisterDelayedCallback(func() {
			parked := rec.byKind(EventNodeParked)
			require.Len(t, parked, 1)
			gatewayActivation = parked[0].ActivationID
			// Complete is rejected for GATEWAY nodes and must not re-emit EventNodeParked.
			env.SignalWorkflow(AdminResolutionSignalName, AdminResolutionSignal{
				NodeID:       "decide",
				ActivationID: gatewayActivation,
				Action:       AdminActionComplete,
			})
		}, time.Minute)

		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(AdminResolutionSignalName, AdminResolutionSignal{
				NodeID:                 "decide",
				ActivationID:           gatewayActivation,
				Action:                 AdminActionRetry,
				WorkflowVariablesPatch: map[string]any{"ready": true},
			})
		}, 2*time.Minute)

		env.ExecuteWorkflow("GraphInterpreterWorkflow", def, map[string]any{"ready": false})
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())

		require.Len(t, rec.byKind(EventNodeParked), 1, "rejected gateway complete must not duplicate node_parked")
		resolved := rec.byKind(EventNodeAdminResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, OutcomeRetried, resolved[0].Outcome)
		require.GreaterOrEqual(t, resolved[0].Duration, 2*time.Minute)
	})
}

func TestLifecycleObserver_EarlyValidationFailureEmitsWorkflowFailed(t *testing.T) {
	rec := &recordedEvents{}
	_, env := newObservedEnv(t, rec)

	def := WorkflowDefinition{
		ID: "invalid_edge_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "missing_node"},
		},
	}

	env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())

	require.Empty(t, rec.byKind(EventWorkflowStarted))
	failed := rec.byKind(EventWorkflowFailed)
	require.Len(t, failed, 1)
	require.Equal(t, "invalid_edge_flow", failed[0].DefinitionID)
	require.Equal(t, ExecutionKindTopLevel, failed[0].ExecutionKind)
	require.Equal(t, OutcomeFailed, failed[0].Outcome)
}

func TestLifecycleObserver_TerminalNonEndNodeEmitsWorkflowCompleted(t *testing.T) {
	rec := &recordedEvents{}
	_, env := newObservedEnv(t, rec)

	def := WorkflowDefinition{
		ID: "terminal_task_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{ID: "final_task", Type: NodeTypeTask, TaskTemplateID: "final_tpl"},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "final_task"},
		},
	}

	acts := &Activities{
		ExecuteTaskActivityHandler: func(_ context.Context, _ TaskPayload) (map[string]any, error) {
			return map[string]any{}, nil
		},
	}
	env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})

	env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	completed := rec.byKind(EventWorkflowCompleted)
	require.Len(t, completed, 1)
	require.Equal(t, "terminal_task_flow", completed[0].DefinitionID)
	require.Equal(t, OutcomeCompleted, completed[0].Outcome)
	require.Empty(t, completed[0].NodeID)
}

func TestLifecycleObserver_PanicIsRecoveredWithoutStallingWorkflow(t *testing.T) {
	rec := &recordedEvents{}
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(
		func(ctx workflow.Context, def WorkflowDefinition, vars map[string]any) (*WorkflowInstance, error) {
			return runGraphInterpreter(ctx, def, vars, func(ev LifecycleEvent) {
				if ev.Kind == EventNodeStarted {
					panic("observer bug")
				}
				rec.observe(ev)
			})
		},
		workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"},
	)

	def := WorkflowDefinition{
		ID: "panic_observer_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{ID: "end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "end"},
		},
	}

	acts := &Activities{
		WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
	}
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})

	env.ExecuteWorkflow("GraphInterpreterWorkflow", def, nil)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var inst *WorkflowInstance
	require.NoError(t, env.GetWorkflowResult(&inst))
	require.Equal(t, StatusCompleted, inst.Status)
	require.Len(t, rec.byKind(EventWorkflowStarted), 1)
	require.Len(t, rec.byKind(EventWorkflowCompleted), 1)
}
