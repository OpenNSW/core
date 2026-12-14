// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package metrics

import (
	"testing"
	"time"

	workflow "github.com/OpenNSW/core/workflow"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func newTestMeterProvider(t *testing.T) (*sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })
	return mp, reader
}

func TestNewWorkflowObserver_NilProviderAndDefaultScope(t *testing.T) {
	obs, err := NewWorkflowObserver(nil, "")
	require.NoError(t, err)
	require.NotPanics(t, func() {
		obs(workflow.LifecycleEvent{
			Kind:          workflow.EventWorkflowStarted,
			ExecutionKind: workflow.ExecutionKindTopLevel,
			DefinitionID:  "approval_flow",
		})
	})
}

func TestNewWorkflowObserver_RecordsWorkflowAndNodeMetrics(t *testing.T) {
	mp, reader := newTestMeterProvider(t)
	obs, err := NewWorkflowObserver(mp, "workflow")
	require.NoError(t, err)

	// Top-level workflow starts, runs a task node, and reaches end_approved.
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventWorkflowStarted,
		ExecutionKind: workflow.ExecutionKindTopLevel,
		DefinitionID:  "approval_flow",
		WorkflowID:    "wf-high-card-1",
		CaseID:        "case-high-card-1",
	})
	obs(workflow.LifecycleEvent{
		Kind:           workflow.EventNodeStarted,
		ExecutionKind:  workflow.ExecutionKindTopLevel,
		DefinitionID:   "approval_flow",
		NodeID:         "submit_form",
		NodeType:       workflow.NodeTypeTask,
		TaskTemplateID: "application_form",
		WorkflowID:     "wf-high-card-1",
		CaseID:         "case-high-card-1",
		ActivationID:   "act-high-card-1",
	})
	obs(workflow.LifecycleEvent{
		Kind:           workflow.EventNodeCompleted,
		ExecutionKind:  workflow.ExecutionKindTopLevel,
		DefinitionID:   "approval_flow",
		NodeID:         "submit_form",
		NodeType:       workflow.NodeTypeTask,
		TaskTemplateID: "application_form",
		Outcome:        workflow.OutcomeCompleted,
		Duration:       12 * time.Second,
		WorkflowID:     "wf-high-card-1",
		CaseID:         "case-high-card-1",
		ActivationID:   "act-high-card-1",
	})
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventWorkflowCompleted,
		ExecutionKind: workflow.ExecutionKindTopLevel,
		DefinitionID:  "approval_flow",
		NodeID:        "end_approved",
		NodeType:      workflow.NodeTypeEnd,
		Outcome:       workflow.OutcomeCompleted,
		Duration:      90 * time.Second,
		WorkflowID:    "wf-high-card-1",
		CaseID:        "case-high-card-1",
	})

	// Fanned-out child workflow starts and fails with abort.
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventWorkflowStarted,
		ExecutionKind: workflow.ExecutionKindSplitChild,
		DefinitionID:  "partner_review",
	})
	obs(workflow.LifecycleEvent{
		Kind:           workflow.EventNodeParked,
		ExecutionKind:  workflow.ExecutionKindSplitChild,
		DefinitionID:   "partner_review",
		NodeID:         "call_partner",
		NodeType:       workflow.NodeTypeTask,
		TaskTemplateID: "partner_review_task",
		ParkCategory:   workflow.ParkCategoryTaskFailure,
	})
	obs(workflow.LifecycleEvent{
		Kind:           workflow.EventNodeAdminResolved,
		ExecutionKind:  workflow.ExecutionKindSplitChild,
		DefinitionID:   "partner_review",
		NodeID:         "call_partner",
		NodeType:       workflow.NodeTypeTask,
		TaskTemplateID: "partner_review_task",
		ParkCategory:   workflow.ParkCategoryTaskFailure,
		Outcome:        workflow.OutcomeAborted,
	})
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventWorkflowFailed,
		ExecutionKind: workflow.ExecutionKindSplitChild,
		DefinitionID:  "partner_review",
		Outcome:       workflow.OutcomeAborted,
		Duration:      30 * time.Second,
	})

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	// Ensure no high-cardinality identifiers leak onto any metric attribute.
	forbidden := map[string]bool{
		"wf-high-card-1":   true,
		"case-high-card-1": true,
		"act-high-card-1":  true,
	}
	metricsByName := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			metricsByName[m.Name] = m
			assertNoForbiddenValues(t, m, forbidden)
		}
	}

	require.Contains(t, metricsByName, "nsw.workflow.started")
	require.Contains(t, metricsByName, "nsw.workflow.completed")
	require.Contains(t, metricsByName, "nsw.workflow.duration")
	require.Contains(t, metricsByName, "nsw.workflow.node.started")
	require.Contains(t, metricsByName, "nsw.workflow.node.completed")
	require.Contains(t, metricsByName, "nsw.workflow.node.duration")
	require.Contains(t, metricsByName, "nsw.workflow.node.parked")
	require.Contains(t, metricsByName, "nsw.workflow.node.admin_resolved")

	// Verify exact end_node_id and outcome on nsw.workflow.completed.
	completedSum := metricsByName["nsw.workflow.completed"].Data.(metricdata.Sum[int64])
	require.Len(t, completedSum.DataPoints, 2)
	var sawApprovalCompleted, sawChildAborted bool
	for _, dp := range completedSum.DataPoints {
		def := attrString(dp.Attributes, "workflow.definition")
		endNode := attrString(dp.Attributes, "end_node_id")
		outcome := attrString(dp.Attributes, "outcome")
		if def == "approval_flow" && endNode == "end_approved" && outcome == "completed" {
			sawApprovalCompleted = true
			require.Equal(t, int64(1), dp.Value)
		}
		if def == "partner_review" && endNode == "" && outcome == "aborted" {
			sawChildAborted = true
			require.Equal(t, int64(1), dp.Value)
		}
	}
	require.True(t, sawApprovalCompleted, "expected approval_flow end_approved completed counter")
	require.True(t, sawChildAborted, "expected partner_review aborted counter")

	// Verify duration histogram recorded 90s for approval_flow.
	durHist := metricsByName["nsw.workflow.duration"].Data.(metricdata.Histogram[float64])
	var sawApprovalDur bool
	for _, dp := range durHist.DataPoints {
		if attrString(dp.Attributes, "workflow.definition") == "approval_flow" {
			sawApprovalDur = true
			require.Equal(t, uint64(1), dp.Count)
			require.InDelta(t, 90.0, dp.Sum, 1e-6)
		}
	}
	require.True(t, sawApprovalDur)
}

func TestNewWorkflowObserver_SkipsInlineSubgraphWrappersButKeepsRealNodes(t *testing.T) {
	mp, reader := newTestMeterProvider(t)
	obs, err := NewWorkflowObserver(mp, "  ")
	require.NoError(t, err)

	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventWorkflowStarted,
		ExecutionKind: workflow.ExecutionKindInlineSubgraph,
		DefinitionID:  "inspection_flow",
	})
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventNodeStarted,
		ExecutionKind: workflow.ExecutionKindInlineSubgraph,
		DefinitionID:  "inspection_flow",
		NodeID:        workflow.InlineSubgraphStartNodeID,
		NodeType:      workflow.NodeTypeStart,
	})
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventNodeCompleted,
		ExecutionKind: workflow.ExecutionKindInlineSubgraph,
		DefinitionID:  "inspection_flow",
		NodeID:        workflow.InlineSubgraphStartNodeID,
		NodeType:      workflow.NodeTypeStart,
		Outcome:       workflow.OutcomeCompleted,
	})
	obs(workflow.LifecycleEvent{
		Kind:           workflow.EventNodeStarted,
		ExecutionKind:  workflow.ExecutionKindInlineSubgraph,
		DefinitionID:   "inspection_flow",
		NodeID:         "lab_check",
		NodeType:       workflow.NodeTypeTask,
		TaskTemplateID: "lab_tpl",
	})
	obs(workflow.LifecycleEvent{
		Kind:           workflow.EventNodeCompleted,
		ExecutionKind:  workflow.ExecutionKindInlineSubgraph,
		DefinitionID:   "inspection_flow",
		NodeID:         "lab_check",
		NodeType:       workflow.NodeTypeTask,
		TaskTemplateID: "lab_tpl",
		Outcome:        workflow.OutcomeCompleted,
		Duration:       5 * time.Second,
	})
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventNodeStarted,
		ExecutionKind: workflow.ExecutionKindInlineSubgraph,
		DefinitionID:  "inspection_flow",
		NodeID:        workflow.InlineSubgraphEndNodeID,
		NodeType:      workflow.NodeTypeEnd,
	})
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventNodeCompleted,
		ExecutionKind: workflow.ExecutionKindInlineSubgraph,
		DefinitionID:  "inspection_flow",
		NodeID:        workflow.InlineSubgraphEndNodeID,
		NodeType:      workflow.NodeTypeEnd,
		Outcome:       workflow.OutcomeCompleted,
	})
	obs(workflow.LifecycleEvent{
		Kind:          workflow.EventWorkflowCompleted,
		ExecutionKind: workflow.ExecutionKindInlineSubgraph,
		DefinitionID:  "inspection_flow",
		NodeID:        workflow.InlineSubgraphEndNodeID,
		Outcome:       workflow.OutcomeCompleted,
	})

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	names := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names[m.Name] = m
		}
	}

	require.NotContains(t, names, "nsw.workflow.started", "inline subgraph should not increment workflow.started")
	require.NotContains(t, names, "nsw.workflow.completed", "inline subgraph should not increment workflow.completed")
	require.Contains(t, names, "nsw.workflow.node.started")
	require.Contains(t, names, "nsw.workflow.node.completed")

	startedSum := names["nsw.workflow.node.started"].Data.(metricdata.Sum[int64])
	require.Len(t, startedSum.DataPoints, 1)
	require.Equal(t, "lab_check", attrString(startedSum.DataPoints[0].Attributes, "node.id"))

	nodeSum := names["nsw.workflow.node.completed"].Data.(metricdata.Sum[int64])
	require.Len(t, nodeSum.DataPoints, 1)
	require.Equal(t, "lab_check", attrString(nodeSum.DataPoints[0].Attributes, "node.id"))
	require.Equal(t, "inspection_flow", attrString(nodeSum.DataPoints[0].Attributes, "workflow.definition"))
	require.Equal(t, "workflow", attrString(nodeSum.DataPoints[0].Attributes, "scope"))
}

func attrString(set attribute.Set, key string) string {
	v, ok := set.Value(attribute.Key(key))
	if !ok {
		return ""
	}
	return v.AsString()
}

func assertNoForbiddenValues(t *testing.T, m metricdata.Metrics, forbidden map[string]bool) {
	t.Helper()
	checkSet := func(set attribute.Set) {
		iter := set.Iter()
		for iter.Next() {
			val := iter.Attribute().Value.String()
			require.False(t, forbidden[val], "forbidden high-cardinality value %q leaked on metric %s", val, m.Name)
		}
	}
	switch d := m.Data.(type) {
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			checkSet(dp.Attributes)
		}
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			checkSet(dp.Attributes)
		}
	}
}
