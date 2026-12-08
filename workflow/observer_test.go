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

func TestLifecycleObserver_TopLevelWithMultipleEndNodesAndCompletionRef(t *testing.T) {
	def := WorkflowDefinition{
		ID: "customs_import_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{ID: "review", Type: NodeTypeTask, TaskTemplateID: "cusdec_review", OutputMapping: map[string]string{"approved": "approved"}},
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

			var gotCompletion WorkflowCompletion
			acts := &Activities{
				ExecuteTaskActivityHandler: func(_ context.Context, _ TaskPayload) (map[string]any, error) {
					return map[string]any{"approved": tc.approved}, nil
				},
				WorkflowCompletedActivityHandler: func(_ context.Context, c WorkflowCompletion) error {
					gotCompletion = c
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

			// WorkflowCompletion carries DefinitionID and exact EndNodeID.
			require.Equal(t, "customs_import_flow", gotCompletion.DefinitionID)
			require.Equal(t, tc.wantEndNode, gotCompletion.EndNodeID)

			// Started event
			started := rec.byKind(EventWorkflowStarted)
			require.Len(t, started, 1)
			require.Equal(t, ExecutionKindTopLevel, started[0].ExecutionKind)
			require.Equal(t, "customs_import_flow", started[0].DefinitionID)
			require.Equal(t, "case-123", started[0].CaseID)
			require.Equal(t, 2, started[0].ManifestVersion)

			// Completed event with exact EndNodeID
			completed := rec.byKind(EventWorkflowCompleted)
			require.Len(t, completed, 1)
			require.Equal(t, ExecutionKindTopLevel, completed[0].ExecutionKind)
			require.Equal(t, "customs_import_flow", completed[0].DefinitionID)
			require.Equal(t, tc.wantEndNode, completed[0].NodeID)
			require.Equal(t, OutcomeCompleted, completed[0].Outcome)

			// Task node completed with TaskTemplateID
			var sawReview bool
			for _, ev := range rec.byKind(EventNodeCompleted) {
				if ev.NodeID == "review" {
					sawReview = true
					require.Equal(t, NodeTypeTask, ev.NodeType)
					require.Equal(t, "cusdec_review", ev.TaskTemplateID)
					require.Equal(t, OutcomeCompleted, ev.Outcome)
				}
			}
			require.True(t, sawReview, "expected EventNodeCompleted for review task node")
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

	ogaDef := WorkflowDefinition{
		ID: "oga_npqs_permit",
		Nodes: []Node{
			{ID: "oga_start", Type: NodeTypeStart},
			{ID: "oga_end_cleared", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "oga_start", TargetID: "oga_end_cleared"},
		},
	}

	parentDef := WorkflowDefinition{
		ID: "consignment_flow",
		Nodes: []Node{
			{ID: "start", Type: NodeTypeStart},
			{
				ID:   "oga_fanout",
				Type: NodeTypeSplitTask,
				SplitTask: &SplitTaskConfig{
					Mode:          SplitModeDifferentTemplates,
					ItemsVariable: "agencies",
					FailureMode:   FailureModeCollectAll,
				},
			},
			{ID: "end_done", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "e1", SourceID: "start", TargetID: "oga_fanout"},
			{ID: "e2", SourceID: "oga_fanout", TargetID: "end_done"},
		},
	}

	acts := &Activities{
		FetchWorkflowDefinitionHandler: func(_ int, templateID string) (WorkflowDefinition, error) {
			require.Equal(t, "oga_npqs_permit", templateID)
			return ogaDef, nil
		},
		WorkflowCompletedActivityHandler: func(context.Context, WorkflowCompletion) error { return nil },
	}
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})

	env.ExecuteWorkflow("GraphInterpreterWorkflow", parentDef, map[string]any{
		"agencies": []map[string]any{
			{"template_id": "oga_npqs_permit", "branch_id": "npqs-1", "payload": map[string]any{}},
		},
	})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var sawParentStart, sawOGAStart bool
	for _, ev := range rec.byKind(EventWorkflowStarted) {
		if ev.DefinitionID == "consignment_flow" && ev.ExecutionKind == ExecutionKindTopLevel {
			sawParentStart = true
		}
		if ev.DefinitionID == "oga_npqs_permit" && ev.ExecutionKind == ExecutionKindSplitChild {
			sawOGAStart = true
		}
	}
	require.True(t, sawParentStart, "expected top-level start event")
	require.True(t, sawOGAStart, "expected split_child start event for OGA child flow")

	var sawOGAComplete bool
	for _, ev := range rec.byKind(EventWorkflowCompleted) {
		if ev.DefinitionID == "oga_npqs_permit" {
			sawOGAComplete = true
			require.Equal(t, ExecutionKindSplitChild, ev.ExecutionKind)
			require.Equal(t, "oga_end_cleared", ev.NodeID)
		}
	}
	require.True(t, sawOGAComplete, "expected split_child completion event with oga_end_cleared")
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
}
