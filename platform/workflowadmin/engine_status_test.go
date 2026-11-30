// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package workflowadmin

import (
	"context"
	"testing"
	"time"

	"fmt"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/OpenNSW/core/taskflow/store"
	workflow "github.com/OpenNSW/core/workflow"
)

func TestService_GetEngineStatus(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	flowID := uuid.NewString()
	now := time.Now()

	instance := &workflow.WorkflowInstance{
		ID:                flowID,
		Status:            workflow.StatusRunning,
		WorkflowVariables: map[string]any{"declared_value": float64(1000)},
		NodeInfo: map[string]*workflow.NodeInfo{
			"node-b": {ID: "node-b", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusRunning, CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second)},
			"node-a": {
				ID: "node-a", Type: workflow.NodeTypeSplitTask, Status: workflow.NodeStatusCompleted, CreatedAt: now, UpdatedAt: now,
				ChildWorkflowIDs: []string{flowID + "--node-a--branch-1", flowID + "--node-a--branch-2"},
			},
			"node-c": {ID: "node-c", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusNotStarted, CreatedAt: now.Add(2 * time.Second), UpdatedAt: now.Add(2 * time.Second)},
		},
		AuditTrail: []string{"workflow started"},
		Edges: []workflow.Edge{
			{ID: "e1", SourceID: "node-a", TargetID: "node-b", Condition: "declared_value > 500"},
		},
	}
	mockWM.On("GetStatus", ctx, flowID).Return(instance, nil)

	result, err := svc.GetEngineStatus(ctx, flowID)
	require.NoError(t, err)
	assert.Equal(t, flowID, result.WorkflowID)
	assert.Equal(t, "RUNNING", result.Status)
	assert.Equal(t, []string{"workflow started"}, result.AuditTrail)
	assert.Equal(t, map[string]any{"declared_value": float64(1000)}, result.GlobalVariables)
	// node-c (NOT_STARTED) is filtered out — only node-a and node-b remain.
	require.Len(t, result.Nodes, 2)
	// Sorted by CreatedAt: node-a (earlier) before node-b.
	assert.Equal(t, "node-a", result.Nodes[0].ID)
	assert.Equal(t, "COMPLETED", result.Nodes[0].Status)
	assert.Equal(t, []string{flowID + "--node-a--branch-1", flowID + "--node-a--branch-2"}, result.Nodes[0].ChildWorkflowIDs)
	assert.Equal(t, "node-b", result.Nodes[1].ID)
	assert.Equal(t, "RUNNING", result.Nodes[1].Status)
	assert.Empty(t, result.Nodes[1].ChildWorkflowIDs)
	// Edges pass straight through, condition included — an admin resolving a GATEWAY parked on
	// "no matching conditions" needs to see exactly what each outgoing edge actually checks.
	require.Len(t, result.Edges, 1)
	assert.Equal(t, workflow.Edge{ID: "e1", SourceID: "node-a", TargetID: "node-b", Condition: "declared_value > 500"}, result.Edges[0])
	mockWM.AssertExpectations(t)
}

// A parked node's category and mappings pass straight through — the resolve UI reads them to tell
// an admin why the node parked and which workflow variables a RETRY reads or a COMPLETE writes.
func TestService_GetEngineStatus_ParkContext(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	flowID := uuid.NewString()
	now := time.Now()

	instance := &workflow.WorkflowInstance{
		ID:     flowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"review": {
				ID: "review:uuid-1", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusAwaitingAdmin, CreatedAt: now, UpdatedAt: now,
				LastError:     "output mapping error: required task variable 'status' not found in task result",
				ParkCategory:  workflow.ParkCategoryOutputMapping,
				InputMapping:  map[string]string{"applicant?": "applicant_ref"},
				OutputMapping: map[string]string{"status": "review.outcome"},
			},
			"intake": {ID: "intake:uuid-2", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusCompleted, CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second)},
		},
	}
	mockWM.On("GetStatus", ctx, flowID).Return(instance, nil)

	result, err := svc.GetEngineStatus(ctx, flowID)
	require.NoError(t, err)
	require.Len(t, result.Nodes, 2)

	parked := result.Nodes[0]
	assert.Equal(t, "review:uuid-1", parked.ID)
	assert.Equal(t, "OUTPUT_MAPPING", parked.ParkCategory)
	assert.Equal(t, map[string]string{"applicant?": "applicant_ref"}, parked.InputMapping)
	assert.Equal(t, map[string]string{"status": "review.outcome"}, parked.OutputMapping)

	// A node that isn't parked carries none of it.
	assert.Empty(t, result.Nodes[1].ParkCategory)
	assert.Nil(t, result.Nodes[1].InputMapping)
	assert.Nil(t, result.Nodes[1].OutputMapping)
	mockWM.AssertExpectations(t)
}

func TestService_GetEngineStatus_NotFound(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	flowID := uuid.NewString()
	mockWM.On("GetStatus", ctx, flowID).Return((*workflow.WorkflowInstance)(nil), fmt.Errorf("%w: workflow not found", workflow.ErrWorkflowNotFound))

	_, err := svc.GetEngineStatus(ctx, flowID)
	assert.ErrorIs(t, err, ErrEngineWorkflowNotFound)
	mockWM.AssertExpectations(t)
}

func TestService_GetEngineStatus_NoWorkflowManager(t *testing.T) {
	svc := newTestService(nil)

	_, err := svc.GetEngineStatus(context.Background(), uuid.NewString())
	assert.Error(t, err)
}

// A TASK node's TaskWorkflowID is filled in from the task store, keyed off
// workflow.VarCaseID rather than the queried workflow ID itself — this matters when
// GetEngineStatus is called on a nested child branch, not just the flow itself.
func TestService_GetEngineStatus_AttachesTaskWorkflowID(t *testing.T) {
	mockWM := new(MockWM)
	mockTaskStore := new(MockTaskStore)
	svc := newTestService(mockTaskStore)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	caseID := uuid.NewString()
	childWorkflowID := uuid.NewString()
	stepID := uuid.NewString()

	instance := &workflow.WorkflowInstance{
		ID:     childWorkflowID,
		Status: workflow.StatusRunning,
		WorkflowVariables: map[string]any{
			workflow.VarCaseID: caseID,
		},
		NodeInfo: map[string]*workflow.NodeInfo{
			"officer_review": {ID: "officer_review", ActivationID: stepID, Type: workflow.NodeTypeTask, Status: workflow.NodeStatusAwaitingAdmin},
			"gateway_node":   {ID: "gateway_node", ActivationID: stepID, Type: workflow.NodeTypeGateway, Status: workflow.NodeStatusCompleted},
		},
	}
	mockWM.On("GetStatus", ctx, childWorkflowID).Return(instance, nil)
	mockTaskStore.On("GetTasks", ctx, store.TaskFilter{CaseID: caseID}).Return([]store.TaskRecord{
		{TaskID: stepID, TaskWorkflowID: "task-wf-" + stepID},
	})

	result, err := svc.GetEngineStatus(ctx, childWorkflowID)
	require.NoError(t, err)
	require.Len(t, result.Nodes, 2)
	byID := map[string]EngineNodeDTO{result.Nodes[0].ID: result.Nodes[0], result.Nodes[1].ID: result.Nodes[1]}
	assert.Equal(t, "task-wf-"+stepID, byID["officer_review"].TaskWorkflowID)
	// Not a TASK node — must not get a TaskWorkflowID even though nothing prevents the map
	// lookup from matching by coincidence.
	assert.Empty(t, byID["gateway_node"].TaskWorkflowID)
	mockWM.AssertExpectations(t)
	mockTaskStore.AssertExpectations(t)
}

func TestService_GetTaskWorkflowEngineStatus(t *testing.T) {
	mockTaskWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterTaskWorkflowManager(mockTaskWM))

	ctx := context.Background()
	taskWorkflowID := "task-wf-officer_review"
	instance := &workflow.WorkflowInstance{
		ID:     taskWorkflowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"map_output": {ID: "map_output", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusAwaitingAdmin, LastError: "output mapping error"},
		},
	}
	mockTaskWM.On("GetStatus", ctx, taskWorkflowID).Return(instance, nil)

	result, err := svc.GetTaskWorkflowEngineStatus(ctx, taskWorkflowID)
	require.NoError(t, err)
	assert.Equal(t, taskWorkflowID, result.WorkflowID)
	require.Len(t, result.Nodes, 1)
	assert.Equal(t, "AWAITING_ADMIN", result.Nodes[0].Status)
	assert.Equal(t, "output mapping error", result.Nodes[0].LastError)
	mockTaskWM.AssertExpectations(t)
}

func TestService_GetTaskWorkflowEngineStatus_NotFound(t *testing.T) {
	mockTaskWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterTaskWorkflowManager(mockTaskWM))

	ctx := context.Background()
	taskWorkflowID := "task-wf-missing"
	mockTaskWM.On("GetStatus", ctx, taskWorkflowID).Return((*workflow.WorkflowInstance)(nil), fmt.Errorf("%w: workflow not found", workflow.ErrWorkflowNotFound))

	_, err := svc.GetTaskWorkflowEngineStatus(ctx, taskWorkflowID)
	assert.ErrorIs(t, err, ErrEngineWorkflowNotFound)
	mockTaskWM.AssertExpectations(t)
}

func TestService_GetTaskWorkflowEngineStatus_NoManager(t *testing.T) {
	svc := newTestService(nil)

	_, err := svc.GetTaskWorkflowEngineStatus(context.Background(), "task-wf-officer_review")
	assert.Error(t, err)
}

// TestService_ResolveAdminIntervention_RoutesByStepID: a resolve names only the parked
// step (EngineNodeDTO.StepID). The service finds the node parked under it and sends core a signal
// carrying both, since core matches pending resolutions on the ActivationID and silently drops a
// signal that names no current parking.
func TestService_ResolveAdminIntervention_RoutesByStepID(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	workflowID := "flow-1"
	stepID := "6aad0417-9a6d-4407-9509-2e51d8fcae99"

	instance := &workflow.WorkflowInstance{
		ID:     workflowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"officer_review": {ID: "officer_review", ActivationID: stepID, Type: workflow.NodeTypeTask, Status: workflow.NodeStatusAwaitingAdmin},
		},
	}
	mockWM.On("GetStatus", ctx, workflowID).Return(instance, nil)
	mockWM.On("ResolveAdminIntervention", ctx, workflowID, "", mock.MatchedBy(func(sig workflow.AdminResolutionSignal) bool {
		return sig.NodeID == "officer_review" && sig.ActivationID == stepID
	})).Return(nil)

	nodeID, err := svc.ResolveAdminIntervention(ctx, workflowID, workflow.AdminResolutionSignal{
		ActivationID: stepID,
		Action:       workflow.AdminActionComplete,
		Reason:       "activity already ran, supplying result manually",
	})
	require.NoError(t, err)
	assert.Equal(t, "officer_review", nodeID)
	mockWM.AssertExpectations(t)
}

// A resolve naming an earlier parking of the node — it was resolved and has parked again under a
// new step ID since the admin loaded the engine status — is rejected rather than applied to the
// newer parking, and no signal is sent.
func TestService_ResolveAdminIntervention_StaleStepID(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	workflowID := "flow-1"
	mockWM.On("GetStatus", ctx, workflowID).Return(&workflow.WorkflowInstance{
		ID:     workflowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"officer_review": {ID: "officer_review", ActivationID: "current-step", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusAwaitingAdmin},
		},
	}, nil)

	_, err := svc.ResolveAdminIntervention(ctx, workflowID, workflow.AdminResolutionSignal{
		ActivationID: "earlier-step",
		Action:       workflow.AdminActionRetry,
		Reason:       "retry",
	})
	assert.ErrorIs(t, err, ErrNodeNotParked)
	mockWM.AssertExpectations(t)
}

// A node parked inside a task workflow is resolved through the task workflow manager, routed by
// its step ID the same way, and the root manager is never consulted.
func TestService_ResolveTaskWorkflowAdminIntervention_UsesTaskManager(t *testing.T) {
	rootWM, taskWM := new(MockWM), new(MockWM)
	rootWM.Test(t) // any call to it fails the test
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(rootWM))
	require.NoError(t, svc.RegisterTaskWorkflowManager(taskWM))

	ctx := context.Background()
	taskWorkflowID := "task-wf-n1_apply:ca7ed707-1dba-43ca-94bf-10eddf00df3c"
	stepID := "6aad0417-9a6d-4407-9509-2e51d8fcae99"
	taskWM.On("GetStatus", ctx, taskWorkflowID).Return(&workflow.WorkflowInstance{
		ID:     taskWorkflowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"review_step": {ID: "review_step", ActivationID: stepID, Type: workflow.NodeTypeTask, Status: workflow.NodeStatusAwaitingAdmin},
		},
	}, nil)
	taskWM.On("ResolveAdminIntervention", ctx, taskWorkflowID, "", mock.MatchedBy(func(sig workflow.AdminResolutionSignal) bool {
		return sig.NodeID == "review_step" && sig.ActivationID == stepID
	})).Return(nil)

	_, err := svc.ResolveTaskWorkflowAdminIntervention(ctx, taskWorkflowID, workflow.AdminResolutionSignal{
		ActivationID: stepID,
		Action:       workflow.AdminActionRetry,
		Reason:       "retry",
	})
	require.NoError(t, err)
	taskWM.AssertExpectations(t)
	rootWM.AssertNotCalled(t, "GetStatus", mock.Anything, mock.Anything)
}

func TestService_ResolveTaskWorkflowAdminIntervention_NoTaskManager(t *testing.T) {
	rootWM := new(MockWM)
	rootWM.Test(t)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(rootWM))

	_, err := svc.ResolveTaskWorkflowAdminIntervention(context.Background(), "task-wf-1", workflow.AdminResolutionSignal{
		Action: workflow.AdminActionRetry,
		Reason: "retry",
	})
	// Not resolved through the root manager instead: that would be a silent fallback.
	assert.ErrorContains(t, err, "no task workflow manager registered")
	rootWM.AssertNotCalled(t, "GetStatus", mock.Anything, mock.Anything)
}

func TestService_ResolveAdminIntervention_UnknownStepID(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	workflowID := "flow-1"
	instance := &workflow.WorkflowInstance{
		ID:     workflowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"officer_review": {ID: "officer_review", ActivationID: "step-1", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusAwaitingAdmin},
		},
	}
	mockWM.On("GetStatus", ctx, workflowID).Return(instance, nil)

	_, err := svc.ResolveAdminIntervention(ctx, workflowID, workflow.AdminResolutionSignal{
		ActivationID: "no-such-step",
		Action:       workflow.AdminActionRetry,
		Reason:       "retry",
	})
	assert.ErrorIs(t, err, ErrNodeNotParked)
	mockWM.AssertExpectations(t)
}

func TestService_ResolveAdminIntervention_NodeNotAwaitingAdmin(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	workflowID := "flow-1"
	instance := &workflow.WorkflowInstance{
		ID:     workflowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"officer_review": {ID: "officer_review", ActivationID: "step-1", Type: workflow.NodeTypeTask, Status: workflow.NodeStatusRunning},
		},
	}
	mockWM.On("GetStatus", ctx, workflowID).Return(instance, nil)

	_, err := svc.ResolveAdminIntervention(ctx, workflowID, workflow.AdminResolutionSignal{
		ActivationID: "step-1",
		Action:       workflow.AdminActionRetry,
		Reason:       "retry",
	})
	assert.ErrorIs(t, err, ErrNodeNotParked)
	mockWM.AssertExpectations(t)
}

func TestService_ResolveAdminIntervention_GatewayCompleteUnsupported(t *testing.T) {
	mockWM := new(MockWM)
	svc := newTestService(nil)
	require.NoError(t, svc.RegisterWorkflowManager(mockWM))

	ctx := context.Background()
	workflowID := "flow-1"
	instance := &workflow.WorkflowInstance{
		ID:     workflowID,
		Status: workflow.StatusRunning,
		NodeInfo: map[string]*workflow.NodeInfo{
			"gw1": {ID: "gw1", ActivationID: "step-1", Type: workflow.NodeTypeGateway, Status: workflow.NodeStatusAwaitingAdmin},
		},
	}
	mockWM.On("GetStatus", ctx, workflowID).Return(instance, nil)

	_, err := svc.ResolveAdminIntervention(ctx, workflowID, workflow.AdminResolutionSignal{
		ActivationID: "step-1",
		Action:       workflow.AdminActionComplete,
		Reason:       "complete",
	})
	assert.ErrorIs(t, err, ErrAdminActionUnsupportedForGateway)
	// ResolveAdminIntervention on the manager must never be called for a rejected action — no
	// expectation was set for it above, so testify would panic on an unexpected call.
	mockWM.AssertExpectations(t)
}
