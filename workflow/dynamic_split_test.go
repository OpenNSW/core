// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

type NSWEngineTestSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
}

func TestNSWEngineTestSuite(t *testing.T) {
	suite.Run(t, new(NSWEngineTestSuite))
}

func (s *NSWEngineTestSuite) TestDynamicFanOutWithDifferentTemplates() {
	env := s.NewTestWorkflowEnvironment()

	// Register activities
	acts := &Activities{}
	env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})

	// 1. Define the first child workflow definition (Phyto)
	phytoDef := WorkflowDefinition{
		ID: "oga_phyto_workflow",
		Nodes: []Node{
			{ID: "p_start", Type: NodeTypeStart},
			{
				ID:             "p_inspect",
				Type:           NodeTypeTask,
				TaskTemplateID: "run_phyto_inspection",
				OutputMapping:  map[string]string{"inspection_status": "phyto_status"},
			},
			{ID: "p_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "pe1", SourceID: "p_start", TargetID: "p_inspect"},
			{ID: "pe2", SourceID: "p_inspect", TargetID: "p_end"},
		},
	}

	// 2. Define the second child workflow definition (Health)
	healthDef := WorkflowDefinition{
		ID: "oga_health_workflow",
		Nodes: []Node{
			{ID: "h_start", Type: NodeTypeStart},
			{
				ID:             "h_inspect",
				Type:           NodeTypeTask,
				TaskTemplateID: "run_health_inspection",
				OutputMapping:  map[string]string{"inspection_status": "health_status"},
			},
			{ID: "h_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "he1", SourceID: "h_start", TargetID: "h_inspect"},
			{ID: "he2", SourceID: "h_inspect", TargetID: "h_end"},
		},
	}

	// 3. Define the Primary Master Consignment Workflow Definition
	masterDef := WorkflowDefinition{
		ID: "master_consignment_workflow",
		Nodes: []Node{
			{ID: "m_start", Type: NodeTypeStart},
			{
				ID:   "m_fanout_oga",
				Type: NodeTypeSplitTask,
				SplitTask: &SplitTaskConfig{
					Mode:            SplitModeDifferentTemplates,
					ItemsVariable:   "active_oga_requirements",
					ResultsVariable: "consolidated_oga_results",
					FailureMode:     FailureModeFailFast,
				},
			},
			{ID: "m_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "me1", SourceID: "m_start", TargetID: "m_fanout_oga"},
			{ID: "me2", SourceID: "m_fanout_oga", TargetID: "m_end"},
		},
	}

	// 4. Mock Definition Hydration Activity Provider
	// The definitions come from the manifest version the master workflow was started with.
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "oga_phyto_workflow", 7).Return(phytoDef, nil)
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "oga_health_workflow", 7).Return(healthDef, nil)

	// Mock Task Activity Processing Handlers. Each branch carries the master's manifest version
	// on its task activations.
	pinned := mock.MatchedBy(func(ref ActivationRef) bool { return ref.ManifestVersion == 7 })
	env.OnActivity("ExecuteTaskActivity", mock.Anything, "run_phyto_inspection", mock.Anything, mock.Anything, pinned).Return(TaskResult{Output: map[string]any{
		"inspection_status": "APPROVED_PHYTO",
	}}, nil)

	env.OnActivity("ExecuteTaskActivity", mock.Anything, "run_health_inspection", mock.Anything, mock.Anything, pinned).Return(TaskResult{Output: map[string]any{
		"inspection_status": "APPROVED_HEALTH",
	}}, nil)

	env.OnActivity("WorkflowCompletedActivity", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	// Register nested sub-workflow runtime interpreter engine
	env.RegisterWorkflowWithOptions(GraphInterpreterWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})

	// 5. Establish initial runtime variables simulating dynamic lookup results
	initialVars := map[string]any{
		VarManifestVersion: 7,
		"active_oga_requirements": []map[string]any{
			{
				"template_id": "oga_phyto_workflow",
				"branch_id":   "oga-phyto",
				"payload": map[string]any{
					"container_id": "CONT-4412",
				},
			},
			{
				"template_id": "oga_health_workflow",
				"branch_id":   "oga-health",
				"payload": map[string]any{
					"container_id": "CONT-4412",
				},
			},
		},
	}

	// Execute Test Execution
	env.ExecuteWorkflow(GraphInterpreterWorkflow, masterDef, initialVars)

	// 6. Architectural Invariants Validation Checks
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	var resultState WorkflowInstance
	err := env.GetWorkflowResult(&resultState)
	s.NoError(err)

	// Assert overall execution status
	s.Equal(StatusCompleted, resultState.Status)

	// Validate variable extraction aggregation results exist back on parent payload scope
	s.Contains(resultState.WorkflowVariables, "consolidated_oga_results")
	results, ok := resultState.WorkflowVariables["consolidated_oga_results"].([]any)
	s.True(ok)
	s.Len(results, 2)

	// Validate results content
	s.Equal("APPROVED_PHYTO", results[0].(map[string]any)["phyto_status"])
	s.Equal("APPROVED_HEALTH", results[1].(map[string]any)["health_status"])

	// The SPLIT_TASK node must record both spawned child workflow IDs, sorted, even though
	// both branches have long since completed by the time this result is read — admin/ops
	// tooling relies on this list surviving past branch completion.
	const defaultTestWorkflowID = "default-test-workflow-id"
	expectedChildIDs := []string{
		FormatChildWorkflowID(defaultTestWorkflowID, defaultTestWorkflowID, "m_fanout_oga", "oga-health"),
		FormatChildWorkflowID(defaultTestWorkflowID, defaultTestWorkflowID, "m_fanout_oga", "oga-phyto"),
	}
	sort.Strings(expectedChildIDs)
	s.Equal(expectedChildIDs, resultState.NodeInfo["m_fanout_oga"].ChildWorkflowIDs)
}

func (s *NSWEngineTestSuite) TestDynamicFanOutWithSameTemplateMode() {
	env := s.NewTestWorkflowEnvironment()

	// Register activities
	acts := &Activities{}
	env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})

	// 1. Define a simple child workflow definition
	childDef := WorkflowDefinition{
		ID: "simple_child_workflow",
		Nodes: []Node{
			{ID: "c_start", Type: NodeTypeStart},
			{
				ID:             "c_task",
				Type:           NodeTypeTask,
				TaskTemplateID: "process_item",
				InputMapping:   map[string]string{"_iter.input.item_id": "item_id"},
				OutputMapping:  map[string]string{"processed_status": "status"},
			},
			{ID: "c_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "ce1", SourceID: "c_start", TargetID: "c_task"},
			{ID: "ce2", SourceID: "c_task", TargetID: "c_end"},
		},
	}

	// 2. Define the Master Workflow Definition using SAME_TEMPLATE mode
	masterDef := WorkflowDefinition{
		ID: "master_same_template_workflow",
		Nodes: []Node{
			{ID: "m_start", Type: NodeTypeStart},
			{
				ID:             "m_fanout",
				Type:           NodeTypeSplitTask,
				TaskTemplateID: "simple_child_workflow", // Statically defined template ID for all branches
				SplitTask: &SplitTaskConfig{
					Mode:            SplitModeSameTemplate,
					ItemsVariable:   "items",
					ResultsVariable: "results",
					FailureMode:     FailureModeFailFast,
				},
			},
			{ID: "m_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "me1", SourceID: "m_start", TargetID: "m_fanout"},
			{ID: "me2", SourceID: "m_fanout", TargetID: "m_end"},
		},
	}

	// 3. Mock Definition Hydration Activity Provider
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "simple_child_workflow", mock.Anything).Return(childDef, nil)

	// Mock Task Activity Processing Handlers
	env.OnActivity("ExecuteTaskActivity", mock.Anything, "process_item", mock.Anything, mock.Anything, mock.Anything).Return(TaskResult{Output: map[string]any{
		"processed_status": "DONE_SUCCESS",
	}}, nil)

	env.OnActivity("WorkflowCompletedActivity", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	// Register nested sub-workflow runtime interpreter engine
	env.RegisterWorkflowWithOptions(GraphInterpreterWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})

	// 4. Establish initial runtime variables (no template_id in the items!)
	initialVars := map[string]any{
		"items": []map[string]any{
			{
				"branch_id": "branch-1",
				"payload":   map[string]any{"item_id": "ITM-101"},
			},
			{
				"branch_id": "branch-2",
				"payload":   map[string]any{"item_id": "ITM-102"},
			},
		},
	}

	// Execute Test Execution
	env.ExecuteWorkflow(GraphInterpreterWorkflow, masterDef, initialVars)

	// 5. Architectural Invariants Validation Checks
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	var resultState WorkflowInstance
	err := env.GetWorkflowResult(&resultState)
	s.NoError(err)

	// Assert overall execution status
	s.Equal(StatusCompleted, resultState.Status)

	// Validate variable extraction aggregation results exist back on parent payload scope
	s.Contains(resultState.WorkflowVariables, "results")
	results, ok := resultState.WorkflowVariables["results"].([]any)
	s.True(ok)
	s.Len(results, 2)
}

func (s *NSWEngineTestSuite) TestDynamicFanOutWithCollectAllFailures() {
	env := s.NewTestWorkflowEnvironment()

	// Register activities
	acts := &Activities{}
	env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})

	// Define simple child workflow definition that will fail
	childDef := WorkflowDefinition{
		ID: "failing_child_workflow",
		Nodes: []Node{
			{ID: "c_start", Type: NodeTypeStart},
			{
				ID:             "c_task",
				Type:           NodeTypeTask,
				TaskTemplateID: "fail_task",
			},
			{ID: "c_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "ce1", SourceID: "c_start", TargetID: "c_task"},
			{ID: "ce2", SourceID: "c_task", TargetID: "c_end"},
		},
	}

	// Define the Master Workflow Definition using COLLECT_ALL failure mode
	masterDef := WorkflowDefinition{
		ID: "master_collect_all_workflow",
		Nodes: []Node{
			{ID: "m_start", Type: NodeTypeStart},
			{
				ID:             "m_fanout",
				Type:           NodeTypeSplitTask,
				TaskTemplateID: "failing_child_workflow",
				SplitTask: &SplitTaskConfig{
					Mode:            SplitModeSameTemplate,
					ItemsVariable:   "items",
					ResultsVariable: "results",
					FailureMode:     FailureModeCollectAll,
				},
			},
			{ID: "m_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "me1", SourceID: "m_start", TargetID: "m_fanout"},
			{ID: "me2", SourceID: "m_fanout", TargetID: "m_end"},
		},
	}

	// Mock Definition Hydration Activity Provider
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "failing_child_workflow", mock.Anything).Return(childDef, nil)

	// Mock Task Activity to fail
	env.OnActivity("ExecuteTaskActivity", mock.Anything, "fail_task", mock.Anything, mock.Anything, mock.Anything).Return(TaskResult{}, errors.New("task failed intentionally"))

	// Register nested sub-workflow runtime interpreter engine
	env.RegisterWorkflowWithOptions(GraphInterpreterWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})

	initialVars := map[string]any{
		"items": []map[string]any{
			{
				"branch_id": "branch-1",
				"payload":   map[string]any{},
			},
			{
				"branch_id": "branch-2",
				"payload":   map[string]any{},
			},
		},
	}

	// Activity failures park each child's c_task node for admin intervention, and the
	// parent's m_fanout node parks once the aggregate failure reaches it. Abort each node
	// to assert the "multiple branches failed" end-state.
	const parentWorkflowID = "master-collect-all-test"
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: parentWorkflowID})

	// taskRetryPolicy retries "fail_task" for about 24h of (skipped) workflow time before
	// giving up and returning the error to the child workflow, so the abort signals must be
	// scheduled well past that.
	for _, branchID := range []string{"branch-1-0", "branch-2-1"} {
		childWorkflowID := FormatChildWorkflowID(parentWorkflowID, parentWorkflowID, "m_fanout", branchID)
		env.RegisterDelayedCallback(func() {
			val, qerr := env.QueryWorkflowByID(childWorkflowID, "GetStatus")
			s.Require().NoError(qerr)
			var instance WorkflowInstance
			s.Require().NoError(val.Get(&instance))
			err := env.SignalWorkflowByID(childWorkflowID, AdminResolutionSignalName, AdminResolutionSignal{
				NodeID:       "c_task",
				ActivationID: instance.NodeInfo["c_task"].ActivationID,
				Action:       AdminActionAbort,
			})
			s.NoError(err)
		}, 48*time.Hour)
	}
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(AdminResolutionSignalName, AdminResolutionSignal{
			NodeID:       "m_fanout",
			ActivationID: parkedActivationID(s.T(), env, "m_fanout"),
			Action:       AdminActionAbort,
		})
	}, 48*time.Hour+time.Second)

	// Execute Test Execution
	env.ExecuteWorkflow(GraphInterpreterWorkflow, masterDef, initialVars)

	s.True(env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	s.Error(err)
	s.Contains(err.Error(), "multiple branches failed")
	s.Contains(err.Error(), "dynamic execution track branch-1-0 ")
	s.Contains(err.Error(), "dynamic execution track branch-2-1 ")

	var resultState WorkflowInstance
	err = env.GetWorkflowResult(&resultState)
	s.Error(err) // Result retrieval fails because workflow failed

	// Retrieve status query directly from the workflow state mock to inspect variables
	val, queryErr := env.QueryWorkflow("GetStatus")
	s.NoError(queryErr)
	var instance WorkflowInstance
	s.NoError(val.Get(&instance))

	// Validate error state details are captured inside the results array on parent scope variables
	s.Contains(instance.WorkflowVariables, "results")
	results, ok := instance.WorkflowVariables["results"].([]any)
	s.True(ok)
	s.Len(results, 2)

	// Check that we captured the branch IDs and error messages correctly
	branch1Result, ok1 := results[0].(map[string]any)
	s.True(ok1)
	s.Equal("branch-1-0", branch1Result["branch_id"])
	s.Contains(branch1Result["error"], "task failed intentionally")

	branch2Result, ok2 := results[1].(map[string]any)
	s.True(ok2)
	s.Equal("branch-2-1", branch2Result["branch_id"])
	s.Contains(branch2Result["error"], "task failed intentionally")
}

func (s *NSWEngineTestSuite) TestDynamicFanOutWithCrossBranchBroadcast() {
	env := s.NewTestWorkflowEnvironment()

	// Register activities
	acts := &Activities{}
	env.RegisterActivityWithOptions(acts.ExecuteTaskActivity, activity.RegisterOptions{Name: "ExecuteTaskActivity"})
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})

	// 1. Define the internal Phyto Workflow Graph Structure (Publish Side)
	phytoDef := WorkflowDefinition{
		ID: "oga_phyto_workflow",
		Nodes: []Node{
			{ID: "p_start", Type: NodeTypeStart},
			{
				ID:             "p_inspect",
				Type:           NodeTypeTask,
				TaskTemplateID: "run_phyto_inspection",
				OutputMapping:  map[string]string{"inspection_status": "phyto_status"},
			},
			{
				ID:   "p_emit",
				Type: NodeTypeSignaling,
				Signaling: &SignalingConfig{
					Type:       SignalingTypeEmit,
					SignalName: "PHYTO_APPROVAL_EMITTED",
				},
				InputMapping: map[string]string{
					"phyto_status": "phyto_status",
				},
			},
			{ID: "p_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "pe1", SourceID: "p_start", TargetID: "p_inspect"},
			{ID: "pe2", SourceID: "p_inspect", TargetID: "p_emit"},
			{ID: "pe3", SourceID: "p_emit", TargetID: "p_end"},
		},
	}

	// 2. Define the internal Health Workflow Graph Structure (Subscribe Side)
	healthDef := WorkflowDefinition{
		ID: "oga_health_workflow",
		Nodes: []Node{
			{ID: "h_start", Type: NodeTypeStart},
			{
				ID:   "h_wait",
				Type: NodeTypeSignaling,
				Signaling: &SignalingConfig{
					Type:       SignalingTypeWait,
					SignalName: "PHYTO_APPROVAL_EMITTED",
				},
				OutputMapping: map[string]string{"phyto_status": "phyto_status"},
			},
			{
				ID:             "h_verify_phyto",
				Type:           NodeTypeTask,
				TaskTemplateID: "verify_cross_border_docs",
			},
			{ID: "h_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "he1", SourceID: "h_start", TargetID: "h_wait"},
			{ID: "he2", SourceID: "h_wait", TargetID: "h_verify_phyto"},
			{ID: "he3", SourceID: "h_verify_phyto", TargetID: "h_end"},
		},
	}

	// 3. Define the Primary Master Consignment Workflow Definition
	masterDef := WorkflowDefinition{
		ID: "master_consignment_workflow",
		Nodes: []Node{
			{ID: "m_start", Type: NodeTypeStart},
			{
				ID:   "m_fanout_oga",
				Type: NodeTypeSplitTask,
				SplitTask: &SplitTaskConfig{
					Mode:            SplitModeDifferentTemplates,
					ItemsVariable:   "active_oga_requirements",
					ResultsVariable: "consolidated_oga_results",
					FailureMode:     FailureModeFailFast,
					IterationKey:    "custom_iter",
				},
			},
			{ID: "m_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "me1", SourceID: "m_start", TargetID: "m_fanout_oga"},
			{ID: "me2", SourceID: "m_fanout_oga", TargetID: "m_end"},
		},
	}

	// 4. Mock Definition Hydration Activity Provider
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "oga_phyto_workflow", mock.Anything).Return(phytoDef, nil)
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "oga_health_workflow", mock.Anything).Return(healthDef, nil)

	// Mock Task Activity Processing Handlers
	env.OnActivity("ExecuteTaskActivity", mock.Anything, "run_phyto_inspection", mock.Anything, mock.Anything, mock.Anything).Return(TaskResult{Output: map[string]any{
		"inspection_status": "APPROVED_CLEAN",
	}}, nil)

	env.OnActivity("ExecuteTaskActivity", mock.Anything, "verify_cross_border_docs", mock.Anything, mock.Anything, mock.Anything).Return(TaskResult{Output: map[string]any{
		"health_clearance": "PASSED_SECURE",
	}}, nil)

	env.OnActivity("WorkflowCompletedActivity", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	// Register nested sub-workflow runtime interpreter engine
	env.RegisterWorkflowWithOptions(GraphInterpreterWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})

	// 5. Establish initial runtime variables simulating dynamic lookup results
	initialVars := map[string]any{
		"active_oga_requirements": []map[string]any{
			{
				"template_id": "oga_phyto_workflow",
				"branch_id":   "oga-phyto",
				"payload": map[string]any{
					"container_id": "CONT-4412",
				},
			},
			{
				"template_id": "oga_health_workflow",
				"branch_id":   "oga-health",
				"payload": map[string]any{
					"container_id": "CONT-4412",
				},
			},
		},
	}

	// Execute Test Execution
	env.ExecuteWorkflow(GraphInterpreterWorkflow, masterDef, initialVars)

	// 6. Architectural Invariants Validation Checks
	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	var resultState WorkflowInstance
	err := env.GetWorkflowResult(&resultState)
	s.NoError(err)

	// Assert overall execution status
	s.Equal(StatusCompleted, resultState.Status)

	// Validate that phyto_status was propagated via cross-branch signal into the health branch result
	results, ok := resultState.WorkflowVariables["consolidated_oga_results"].([]any)
	s.True(ok, "consolidated_oga_results should be []any")
	s.Len(results, 2)
	healthResult, ok := results[1].(map[string]any)
	s.True(ok, "health branch result should be map[string]any")
	s.Equal("APPROVED_CLEAN", healthResult["phyto_status"])
}

// TestConcurrentSplitTasksDoNotCrossTalkBroadcast guards against the broadcast channel being
// shared between two SPLIT_TASK nodes that run concurrently in the same workflow execution
// (e.g. both reachable from a PARALLEL_SPLIT gateway): the broadcast channel is scoped per
// split node so that broadcasts emitted by one split task group are not cross-talked or
// misrouted to a concurrent group's monitorChildWorkflows.
func (s *NSWEngineTestSuite) TestConcurrentSplitTasksDoNotCrossTalkBroadcast() {
	env := s.NewTestWorkflowEnvironment()

	acts := &Activities{}
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})
	env.OnActivity("WorkflowCompletedActivity", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	// Reusable emit/wait template pair, parameterized per-branch via the iteration payload so
	// the same two templates serve both concurrent groups.
	emitDef := WorkflowDefinition{
		ID: "signal_emitter",
		Nodes: []Node{
			{ID: "e_start", Type: NodeTypeStart},
			{
				ID:   "e_emit",
				Type: NodeTypeSignaling,
				Signaling: &SignalingConfig{
					Type:       SignalingTypeEmit,
					SignalName: "SYNC_SIGNAL",
				},
				InputMapping: map[string]string{
					"custom_iter.input.tag": "tag",
				},
			},
			{ID: "e_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "ee1", SourceID: "e_start", TargetID: "e_emit"},
			{ID: "ee2", SourceID: "e_emit", TargetID: "e_end"},
		},
	}

	waitDef := WorkflowDefinition{
		ID: "signal_waiter",
		Nodes: []Node{
			{ID: "w_start", Type: NodeTypeStart},
			{
				ID:   "w_wait",
				Type: NodeTypeSignaling,
				Signaling: &SignalingConfig{
					Type:       SignalingTypeWait,
					SignalName: "SYNC_SIGNAL",
				},
				OutputMapping: map[string]string{"tag": "received_tag"},
			},
			{ID: "w_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "we1", SourceID: "w_start", TargetID: "w_wait"},
			{ID: "we2", SourceID: "w_wait", TargetID: "w_end"},
		},
	}

	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "signal_emitter", mock.Anything).Return(emitDef, nil)
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "signal_waiter", mock.Anything).Return(waitDef, nil)

	// Master: PARALLEL_SPLIT fans out into two independent SPLIT_TASK groups (A and B), each
	// running its own emit/wait pair concurrently, then PARALLEL_JOIN converges before END.
	masterDef := WorkflowDefinition{
		ID: "concurrent_split_master",
		Nodes: []Node{
			{ID: "m_start", Type: NodeTypeStart},
			{ID: "m_psplit", Type: NodeTypeGateway, GatewayType: GatewayTypeParallelSplit},
			{
				ID:   "m_fanout_a",
				Type: NodeTypeSplitTask,
				SplitTask: &SplitTaskConfig{
					Mode:            SplitModeDifferentTemplates,
					ItemsVariable:   "group_a_items",
					ResultsVariable: "group_a_results",
					FailureMode:     FailureModeFailFast,
					IterationKey:    "custom_iter",
				},
			},
			{
				ID:   "m_fanout_b",
				Type: NodeTypeSplitTask,
				SplitTask: &SplitTaskConfig{
					Mode:            SplitModeDifferentTemplates,
					ItemsVariable:   "group_b_items",
					ResultsVariable: "group_b_results",
					FailureMode:     FailureModeFailFast,
					IterationKey:    "custom_iter",
				},
			},
			{ID: "m_pjoin", Type: NodeTypeGateway, GatewayType: GatewayTypeParallelJoin, ParallelJoin: &ParallelJoinConfig{GatewayNodeID: "m_psplit"}},
			{ID: "m_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "me1", SourceID: "m_start", TargetID: "m_psplit"},
			{ID: "me2", SourceID: "m_psplit", TargetID: "m_fanout_a"},
			{ID: "me3", SourceID: "m_psplit", TargetID: "m_fanout_b"},
			{ID: "me4", SourceID: "m_fanout_a", TargetID: "m_pjoin"},
			{ID: "me5", SourceID: "m_fanout_b", TargetID: "m_pjoin"},
			{ID: "me6", SourceID: "m_pjoin", TargetID: "m_end"},
		},
	}

	env.RegisterWorkflowWithOptions(GraphInterpreterWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})

	initialVars := map[string]any{
		"group_a_items": []map[string]any{
			{
				"template_id": "signal_emitter",
				"branch_id":   "a-emit",
				"payload":     map[string]any{"tag": "A"},
			},
			{
				"template_id": "signal_waiter",
				"branch_id":   "a-wait",
				"payload":     map[string]any{},
			},
		},
		"group_b_items": []map[string]any{
			{
				"template_id": "signal_emitter",
				"branch_id":   "b-emit",
				"payload":     map[string]any{"tag": "B"},
			},
			{
				"template_id": "signal_waiter",
				"branch_id":   "b-wait",
				"payload":     map[string]any{},
			},
		},
	}

	env.ExecuteWorkflow(GraphInterpreterWorkflow, masterDef, initialVars)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	var resultState WorkflowInstance
	err := env.GetWorkflowResult(&resultState)
	s.NoError(err)
	s.Equal(StatusCompleted, resultState.Status)

	groupAResults, ok := resultState.WorkflowVariables["group_a_results"].([]any)
	s.True(ok, "group_a_results should be []any")
	s.Len(groupAResults, 2)
	groupAWaitResult, ok := groupAResults[1].(map[string]any)
	s.True(ok, "group A wait branch result should be map[string]any")
	s.Equal("A", groupAWaitResult["received_tag"], "group A's waiter must receive group A's own broadcast, not group B's")

	groupBResults, ok := resultState.WorkflowVariables["group_b_results"].([]any)
	s.True(ok, "group_b_results should be []any")
	s.Len(groupBResults, 2)
	groupBWaitResult, ok := groupBResults[1].(map[string]any)
	s.True(ok, "group B wait branch result should be map[string]any")
	s.Equal("B", groupBWaitResult["received_tag"], "group B's waiter must receive group B's own broadcast, not group A's")
}

// splitWithChildEndNodeDefs returns a minimal master workflow that fans out to two trivial
// (start -> end) child branches, used by the completion-hook regression tests below.
func splitWithChildEndNodeDefs() (master WorkflowDefinition, initialVars map[string]any) {
	master = WorkflowDefinition{
		ID: "master_wf",
		Nodes: []Node{
			{ID: "m_start", Type: NodeTypeStart},
			{
				ID:             "m_fanout",
				Type:           NodeTypeSplitTask,
				TaskTemplateID: "child_wf",
				SplitTask: &SplitTaskConfig{
					Mode:          SplitModeSameTemplate,
					ItemsVariable: "items",
					FailureMode:   FailureModeFailFast,
				},
			},
			{ID: "m_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{
			{ID: "me1", SourceID: "m_start", TargetID: "m_fanout"},
			{ID: "me2", SourceID: "m_fanout", TargetID: "m_end"},
		},
	}
	initialVars = map[string]any{
		"items": []map[string]any{
			{"branch_id": "b1", "payload": map[string]any{}},
			{"branch_id": "b2", "payload": map[string]any{}},
		},
	}
	return master, initialVars
}

// TestChildBranchEndNodeDoesNotFireCompletionHook asserts the WorkflowCompletedActivity
// completion hook fires exactly once — for the top-level workflow — and never for the child
// branches spawned by a SPLIT_TASK node. The hook is documented as running when "the overall
// workflow" completes; firing it per-branch (with each branch's synthetic child workflow ID)
// is both semantically wrong and a hang risk (see the sibling test below).
func (s *NSWEngineTestSuite) TestChildBranchEndNodeDoesNotFireCompletionHook() {
	env := s.NewTestWorkflowEnvironment()

	acts := &Activities{}
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})

	childDef := WorkflowDefinition{
		ID: "child_wf",
		Nodes: []Node{
			{ID: "c_start", Type: NodeTypeStart},
			{ID: "c_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{{ID: "ce1", SourceID: "c_start", TargetID: "c_end"}},
	}
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "child_wf", mock.Anything).Return(childDef, nil)

	// Guard against concurrent appends under -race if multiple branches fire the hook concurrently.
	var mu sync.Mutex
	var completedIDs []string
	env.OnActivity("WorkflowCompletedActivity", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, workflowID string, _ map[string]any, _ int64, _ CompletionRef) error {
			mu.Lock()
			completedIDs = append(completedIDs, workflowID)
			mu.Unlock()
			return nil
		})

	env.RegisterWorkflowWithOptions(GraphInterpreterWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: "master-1"})

	masterDef, initialVars := splitWithChildEndNodeDefs()
	env.ExecuteWorkflow(GraphInterpreterWorkflow, masterDef, initialVars)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	// Only the top-level workflow fires the hook — not the two child branches.
	s.Equal([]string{"master-1"}, completedIDs,
		"completion hook must fire once for the top-level workflow only, not per child branch")
}

// TestChildBranchCompletionHandlerErrorDoesNotHang verifies that when the host's completion handler
// errors on synthetic child branch IDs not found in the registry, the overall workflow completes
// successfully: child branches must not invoke the completion hook at their END node, which would
// otherwise park the branch and cause the parent's monitorChildWorkflows to block.
func (s *NSWEngineTestSuite) TestChildBranchCompletionHandlerErrorDoesNotHang() {
	env := s.NewTestWorkflowEnvironment()

	acts := &Activities{}
	env.RegisterActivityWithOptions(acts.WorkflowCompletedActivity, activity.RegisterOptions{Name: "WorkflowCompletedActivity"})
	env.RegisterActivityWithOptions(acts.AdminParkActivity, activity.RegisterOptions{Name: "AdminParkActivity"})
	env.RegisterActivityWithOptions(acts.FetchWorkflowDefinitionActivity, activity.RegisterOptions{Name: "FetchWorkflowDefinitionActivity"})

	childDef := WorkflowDefinition{
		ID: "child_wf",
		Nodes: []Node{
			{ID: "c_start", Type: NodeTypeStart},
			{ID: "c_end", Type: NodeTypeEnd},
		},
		Edges: []Edge{{ID: "ce1", SourceID: "c_start", TargetID: "c_end"}},
	}
	env.OnActivity("FetchWorkflowDefinitionActivity", mock.Anything, "child_wf", mock.Anything).Return(childDef, nil)

	// The host recognizes only the top-level workflow; synthetic child IDs (which contain "--")
	// return an error, as a real DB-backed completion handler keyed by workflow ID would.
	env.OnActivity("WorkflowCompletedActivity", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, workflowID string, _ map[string]any, _ int64, _ CompletionRef) error {
			if strings.Contains(workflowID, "--") {
				return fmt.Errorf("workflow %s not found in host registry", workflowID)
			}
			return nil
		})

	env.RegisterWorkflowWithOptions(GraphInterpreterWorkflow, workflow.RegisterOptions{Name: "GraphInterpreterWorkflow"})
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: "master-1"})

	masterDef, initialVars := splitWithChildEndNodeDefs()
	env.ExecuteWorkflow(GraphInterpreterWorkflow, masterDef, initialVars)

	s.True(env.IsWorkflowCompleted())
	s.NoError(env.GetWorkflowError())

	var resultState WorkflowInstance
	s.NoError(env.GetWorkflowResult(&resultState))
	s.Equal(StatusCompleted, resultState.Status)
}
