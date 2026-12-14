// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package metrics provides OpenTelemetry metric adapters for OpenNSW core hooks.
package metrics

import (
	"context"
	"fmt"
	"strings"

	workflow "github.com/OpenNSW/core/workflow"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

const workflowMetricsScope = "github.com/OpenNSW/core/platform/metrics/workflow"

// NewWorkflowObserver returns a workflow.LifecycleObserver that translates
// engine lifecycle events into bounded, low-cardinality OpenTelemetry counters
// and histograms on mp.
//
// scope distinguishes workflow runners (for example "workflow" for macro flows
// and "task" for micro task flows) and defaults to "workflow" when empty. A nil
// mp uses a no-op meter provider.
//
// Synthetic inline subgraphs extracted by BATCH_SPLIT or PARALLEL_SPLIT
// gateways do not increment workflow start/completion counters, and their
// synthetic _batch_start/_batch_end nodes are skipped; real nodes inside those
// branches are still recorded under the owning workflow definition.
// High-cardinality event fields (WorkflowID, RunID, CaseID, ActivationID, Seq)
// are never attached as metric attributes.
func NewWorkflowObserver(mp metric.MeterProvider, scope string) (workflow.LifecycleObserver, error) {
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "workflow"
	}

	meter := mp.Meter(workflowMetricsScope)

	wfStarted, err := meter.Int64Counter(
		"nsw.workflow.started",
		metric.WithUnit("{execution}"),
		metric.WithDescription("Number of workflow executions started."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.started: %w", err)
	}

	wfCompleted, err := meter.Int64Counter(
		"nsw.workflow.completed",
		metric.WithUnit("{execution}"),
		metric.WithDescription("Number of workflow executions finished, by end node and outcome."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.completed: %w", err)
	}

	wfDuration, err := meter.Float64Histogram(
		"nsw.workflow.duration",
		metric.WithUnit("s"),
		metric.WithDescription("End-to-end duration of finished workflow executions."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.duration: %w", err)
	}

	nodeStarted, err := meter.Int64Counter(
		"nsw.workflow.node.started",
		metric.WithUnit("{node}"),
		metric.WithDescription("Number of workflow node runs started."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.node.started: %w", err)
	}

	nodeCompleted, err := meter.Int64Counter(
		"nsw.workflow.node.completed",
		metric.WithUnit("{node}"),
		metric.WithDescription("Number of workflow nodes completed."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.node.completed: %w", err)
	}

	nodeDuration, err := meter.Float64Histogram(
		"nsw.workflow.node.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of completed workflow nodes."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.node.duration: %w", err)
	}

	nodeParked, err := meter.Int64Counter(
		"nsw.workflow.node.parked",
		metric.WithUnit("{park}"),
		metric.WithDescription("Number of workflow nodes parked for admin intervention."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.node.parked: %w", err)
	}

	nodeResolved, err := meter.Int64Counter(
		"nsw.workflow.node.admin_resolved",
		metric.WithUnit("{resolution}"),
		metric.WithDescription("Number of parked workflow nodes resolved by an admin."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.workflow.node.admin_resolved: %w", err)
	}

	bg := context.Background()
	scopeAttr := attribute.String("scope", scope)

	return func(ev workflow.LifecycleEvent) {
		switch ev.Kind {
		case workflow.EventWorkflowStarted:
			if ev.ExecutionKind == workflow.ExecutionKindInlineSubgraph {
				return
			}
			wfStarted.Add(bg, 1, metric.WithAttributes(
				scopeAttr,
				attribute.String("workflow.definition", ev.DefinitionID),
				attribute.String("execution.kind", string(ev.ExecutionKind)),
			))

		case workflow.EventWorkflowCompleted, workflow.EventWorkflowFailed:
			if ev.ExecutionKind == workflow.ExecutionKindInlineSubgraph {
				return
			}
			attrs := metric.WithAttributes(
				scopeAttr,
				attribute.String("workflow.definition", ev.DefinitionID),
				attribute.String("execution.kind", string(ev.ExecutionKind)),
				attribute.String("end_node_id", ev.NodeID),
				attribute.String("outcome", ev.Outcome),
			)
			wfCompleted.Add(bg, 1, attrs)
			wfDuration.Record(bg, ev.Duration.Seconds(), attrs)

		case workflow.EventNodeStarted:
			if isSyntheticInlineNode(ev) {
				return
			}
			nodeStarted.Add(bg, 1, metric.WithAttributes(
				scopeAttr,
				attribute.String("workflow.definition", ev.DefinitionID),
				attribute.String("node.id", ev.NodeID),
				attribute.String("node.type", string(ev.NodeType)),
				attribute.String("task.template", ev.TaskTemplateID),
			))

		case workflow.EventNodeCompleted:
			if isSyntheticInlineNode(ev) {
				return
			}
			attrs := metric.WithAttributes(
				scopeAttr,
				attribute.String("workflow.definition", ev.DefinitionID),
				attribute.String("node.id", ev.NodeID),
				attribute.String("node.type", string(ev.NodeType)),
				attribute.String("task.template", ev.TaskTemplateID),
				attribute.String("outcome", ev.Outcome),
			)
			nodeCompleted.Add(bg, 1, attrs)
			nodeDuration.Record(bg, ev.Duration.Seconds(), attrs)

		case workflow.EventNodeParked:
			nodeParked.Add(bg, 1, metric.WithAttributes(
				scopeAttr,
				attribute.String("workflow.definition", ev.DefinitionID),
				attribute.String("node.id", ev.NodeID),
				attribute.String("node.type", string(ev.NodeType)),
				attribute.String("task.template", ev.TaskTemplateID),
				attribute.String("park.category", string(ev.ParkCategory)),
			))

		case workflow.EventNodeAdminResolved:
			nodeResolved.Add(bg, 1, metric.WithAttributes(
				scopeAttr,
				attribute.String("workflow.definition", ev.DefinitionID),
				attribute.String("node.id", ev.NodeID),
				attribute.String("node.type", string(ev.NodeType)),
				attribute.String("task.template", ev.TaskTemplateID),
				attribute.String("park.category", string(ev.ParkCategory)),
				attribute.String("outcome", ev.Outcome),
			))
		}
	}, nil
}

func isSyntheticInlineNode(ev workflow.LifecycleEvent) bool {
	if ev.ExecutionKind != workflow.ExecutionKindInlineSubgraph {
		return false
	}
	return ev.NodeID == workflow.InlineSubgraphStartNodeID || ev.NodeID == workflow.InlineSubgraphEndNodeID
}
