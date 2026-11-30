// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package workflowadmin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/OpenNSW/core/taskflow/store"
	workflow "github.com/OpenNSW/core/workflow"
)

// EngineNodeDTO is a presentational view of one DAG node's raw engine state, as
// tracked by the workflow engine itself (workflow.NodeInfo), not the view of
// its tasks that a host derives from the task store.
//
// TODO: ID, LastError, ParkCategory, InputMapping, OutputMapping, CreatedAt, UpdatedAt,
// ChildWorkflowIDs and CachedTaskResult are plain copies of workflow.NodeInfo fields; revisit
// whether they need their own struct.
type EngineNodeDTO struct {
	// ID is the node's ID in the workflow definition. It names the node, not a run of it, so it
	// stays the same across retries and loop revisits; StepID addresses the current run.
	ID string `json:"id"`
	// StepID identifies the node's latest run (core's NodeInfo.ActivationID); a retry or loop
	// revisit gives it a new one. A parked node is resolved by it, so a resolve made against an
	// earlier parking of the same node is rejected instead of acting on a later one.
	StepID         string `json:"step_id,omitempty"`
	Type           string `json:"type"`
	GatewayType    string `json:"gateway_type,omitempty"`
	TaskTemplateID string `json:"task_template_id,omitempty"`
	Status         string `json:"status"`
	LastError      string `json:"last_error,omitempty"`
	// ParkCategory says why a node in AWAITING_ADMIN parked (INPUT_MAPPING, OUTPUT_MAPPING,
	// TASK_FAILURE, GATEWAY_CONDITION, SPLIT_DATA, CHILD_FAILURE, DEFINITION_ERROR, ADMIN_FORCED or
	// UNKNOWN), so the UI can guide an admin without parsing LastError.
	ParkCategory string `json:"park_category,omitempty"`
	// InputMapping and OutputMapping are the node's mappings, set only while it is parked. In
	// InputMapping the key is the workflow variable read (a trailing "?" or "?!" marks it
	// optional) and the value is the task input it fills; in OutputMapping the key is the task
	// result field and the value is the workflow variable it writes. There a trailing "?" marks
	// the field optional, and the variable keeps its value when the field is absent; with "?!",
	// the variable is removed instead. So a RETRY fixes InputMapping keys, and a COMPLETE patch
	// supplies OutputMapping values.
	InputMapping  map[string]string `json:"input_mapping,omitempty"`
	OutputMapping map[string]string `json:"output_mapping,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
	// ChildWorkflowIDs lists any child workflow executions spawned by this node (SPLIT_TASK /
	// BATCH_SPLIT). Each ID can be fetched via the same engine-status endpoint (it treats the
	// path parameter as a workflow ID, not a case record) to drill down, regardless of
	// whether that child has since completed.
	ChildWorkflowIDs []string `json:"child_workflow_ids,omitempty"`
	// TaskWorkflowID is set only for a TASK node whose task has actually started (there's a
	// matching store.TaskRecord) — the workflow ID of the independent per-task ("micro") workflow
	// spawned to fulfill it, on a separate manager/task queue from this node's own workflow (see
	// Service.taskWm). Fetch it via the task-workflow engine-status endpoint to drill down — a
	// node parked inside it is otherwise invisible here, since from this node's own workflow's
	// point of view the TASK node is just pending completion.
	TaskWorkflowID string `json:"task_workflow_id,omitempty"`
	// CachedTaskResult is the raw Activity result of a TASK node whose Activity already ran, until
	// the node completes. It shows an admin what came back before choosing RETRY or COMPLETE.
	CachedTaskResult map[string]any `json:"cached_task_result,omitempty"`
}

// EngineStatusDTO is one workflow's raw engine state: a case's flow, or a child
// workflow of one.
type EngineStatusDTO struct {
	WorkflowID string          `json:"workflow_id"`
	Status     string          `json:"status"`
	Nodes      []EngineNodeDTO `json:"nodes"`
	AuditTrail []string        `json:"audit_trail"`
	// GlobalVariables is the workflow instance's shared, dynamic business data
	// (workflow.WorkflowInstance.WorkflowVariables) — workflow-wide, not per node; every node in
	// this workflow sees the same snapshot. May hold business/PII data, hence the admin read scope
	// rather than the scope applicants read their own cases with.
	GlobalVariables map[string]any `json:"global_variables,omitempty"`
	// Edges are the workflow's graph connections (workflow.WorkflowInstance.Edges). Source and
	// target are the node IDs in Nodes[i].ID; conditions are verbatim. Lets an admin see what
	// a parked GATEWAY's outgoing edges check.
	Edges []workflow.Edge `json:"edges,omitempty"`
}

// ErrEngineWorkflowNotFound is returned by GetEngineStatus when no workflow
// execution exists for the given ID on the registered workflow manager.
var ErrEngineWorkflowNotFound = errors.New("workflow execution not found")

// ErrNodeNotParked is returned by ResolveAdminIntervention when no node is parked in AWAITING_ADMIN
// under the requested step: the step is unknown, already resolved, or an earlier parking of a node
// that has since parked again under a new step. Core silently drops a signal for such a step, so
// we check first.
var ErrNodeNotParked = errors.New("node is not currently awaiting admin intervention")

// ErrAdminActionUnsupportedForGateway is returned for COMPLETE on a GATEWAY, which core would only
// log and re-park: a gateway's routing can't be bypassed.
var ErrAdminActionUnsupportedForGateway = errors.New("complete is not supported for GATEWAY nodes; use retry or abort")

// ErrAdminInterventionUnsupported is returned when the workflow manager doesn't implement
// workflow.AdminInterventionResolver.
var ErrAdminInterventionUnsupported = errors.New("workflow manager does not support resolving admin interventions")

// GetEngineStatus returns the raw engine state for workflowID — one of a case's flows,
// or (queried the same way, via this same endpoint) a nested child spawned by a SPLIT_TASK/
// BATCH_SPLIT/PARALLEL_SPLIT node — straight from the registered workflow.Manager, an interface
// so this stays agnostic to whatever engine actually backs it. It checks no ownership of
// the case: the admin routes are gated on the admin scopes instead.
//
// Each TASK node's DTO is additionally enriched with TaskWorkflowID, when its task has actually
// started.
func (s *Service) GetEngineStatus(ctx context.Context, workflowID string) (*EngineStatusDTO, error) {
	if s.wm == nil {
		return nil, fmt.Errorf("no workflow manager registered for workflowadmin.Service")
	}

	instance, err := s.wm.GetStatus(ctx, workflowID)
	if err != nil {
		if errors.Is(err, workflow.ErrWorkflowNotFound) {
			return nil, ErrEngineWorkflowNotFound
		}
		return nil, fmt.Errorf("failed to get engine status for workflow %s: %w", workflowID, err)
	}

	dto := buildEngineStatusDTO(workflowID, instance)
	// Fetches every task record for the whole case, not just the ones under workflowID's
	// own branch — the task store only supports filtering by case ID (see
	// attachTaskWorkflowIDs), so a nested child-branch call re-fetches the same case-wide
	// list. Acceptable for an admin screen opened manually and rarely; would need a narrower
	// query on the task store itself (TaskRecord.ParentWorkflowID already holds the more specific
	// ID, but nothing queries by it) if this ever shows up as an actual cost.
	s.attachTaskWorkflowIDs(ctx, instance, dto.Nodes)
	return dto, nil
}

// GetTaskWorkflowEngineStatus returns the raw engine state for taskWorkflowID — the independent
// per-task ("micro") workflow a TASK node spawned to fulfill it (see EngineNodeDTO.TaskWorkflowID)
// — from the registered task-workflow manager, a separate manager/task queue from the one
// GetEngineStatus queries.
func (s *Service) GetTaskWorkflowEngineStatus(ctx context.Context, taskWorkflowID string) (*EngineStatusDTO, error) {
	if s.taskWm == nil {
		return nil, fmt.Errorf("no task workflow manager registered for workflowadmin.Service")
	}

	instance, err := s.taskWm.GetStatus(ctx, taskWorkflowID)
	if err != nil {
		if errors.Is(err, workflow.ErrWorkflowNotFound) {
			return nil, ErrEngineWorkflowNotFound
		}
		return nil, fmt.Errorf("failed to get engine status for task workflow %s: %w", taskWorkflowID, err)
	}

	return buildEngineStatusDTO(taskWorkflowID, instance), nil
}

// buildEngineStatusDTO converts a *workflow.WorkflowInstance into the presentational DTO shared
// by GetEngineStatus and GetTaskWorkflowEngineStatus — the two differ only in which
// workflow.Manager they queried and whether TaskWorkflowID enrichment applies.
func buildEngineStatusDTO(workflowID string, instance *workflow.WorkflowInstance) *EngineStatusDTO {
	nodes := make([]EngineNodeDTO, 0, len(instance.NodeInfo))
	for _, n := range instance.NodeInfo {
		// A DAG can define far more nodes than are ever relevant to look at — omit ones the
		// interpreter hasn't reached yet, since "not started" carries no ops-actionable signal.
		if n.Status == workflow.NodeStatusNotStarted {
			continue
		}
		nodes = append(nodes, EngineNodeDTO{
			ID:               n.ID,
			StepID:           n.ActivationID,
			Type:             string(n.Type),
			GatewayType:      string(n.GatewayType),
			TaskTemplateID:   n.TaskTemplateID,
			Status:           string(n.Status),
			LastError:        n.LastError,
			ParkCategory:     string(n.ParkCategory),
			InputMapping:     n.InputMapping,
			OutputMapping:    n.OutputMapping,
			CreatedAt:        n.CreatedAt,
			UpdatedAt:        n.UpdatedAt,
			ChildWorkflowIDs: n.ChildWorkflowIDs,
			CachedTaskResult: n.CachedTaskResult,
		})
	}
	// NodeInfo is a map; sort for a stable, readable response instead of
	// random iteration order.
	sort.Slice(nodes, func(i, j int) bool {
		if !nodes[i].CreatedAt.Equal(nodes[j].CreatedAt) {
			return nodes[i].CreatedAt.Before(nodes[j].CreatedAt)
		}
		return nodes[i].ID < nodes[j].ID
	})

	return &EngineStatusDTO{
		WorkflowID:      workflowID,
		Status:          string(instance.Status),
		Nodes:           nodes,
		AuditTrail:      instance.AuditTrail,
		GlobalVariables: instance.WorkflowVariables,
		Edges:           instance.Edges,
	}
}

// attachTaskWorkflowIDs fills in TaskWorkflowID on each TASK-type node in nodes, when its task
// has started. Task records are stored keyed by the case ID
// (store.TaskRecord.CaseID) even for a node nested several levels deep in a
// BATCH_SPLIT/PARALLEL_SPLIT branch — so the case ID is read off instance.WorkflowVariables
// (workflow.VarCaseID, propagated by the engine to every level of nesting) rather than
// assumed to be the workflowID GetEngineStatus was actually called with. Best-effort: if
// taskStore is nil or the case ID can't be determined, nodes are left without TaskWorkflowID
// rather than failing the whole engine-status read.
func (s *Service) attachTaskWorkflowIDs(ctx context.Context, instance *workflow.WorkflowInstance, nodes []EngineNodeDTO) {
	if s.taskStore == nil {
		return
	}
	caseID, _ := instance.WorkflowVariables[workflow.VarCaseID].(string)
	if caseID == "" {
		return
	}

	tasks, err := s.taskStore.GetTasks(ctx, store.TaskFilter{CaseID: caseID})
	if err != nil {
		slog.WarnContext(ctx, "workflowadmin: task workflow ids unavailable for engine status", "caseId", caseID, "error", err)
		return
	}
	byTaskID := make(map[string]string, len(nodes))
	for _, rec := range tasks {
		if rec.TaskWorkflowID != "" {
			byTaskID[rec.TaskID] = rec.TaskWorkflowID
		}
	}
	for i := range nodes {
		if nodes[i].Type == string(workflow.NodeTypeTask) {
			nodes[i].TaskWorkflowID = byTaskID[nodes[i].StepID]
		}
	}
}

// ResolveAdminIntervention sends an admin's decision (RETRY/COMPLETE/ABORT) to a node parked
// in AWAITING_ADMIN on workflowID, one of a case's flows or one of its child-branch
// workflows, through the same manager GetEngineStatus queries. A task workflow is a separate ID
// space on its own manager: see ResolveTaskWorkflowAdminIntervention. sig.ActivationID names the
// parked step.
//
// nodeID is the resolved node's ID in the workflow definition (e.g. "officer_review"), not a run
// of it. It is returned only so the caller can audit which node was resolved in readable terms;
// the step ID is what addresses the run.
func (s *Service) ResolveAdminIntervention(ctx context.Context, workflowID string, sig workflow.AdminResolutionSignal) (nodeID string, err error) {
	if s.wm == nil {
		return "", fmt.Errorf("no workflow manager registered for workflowadmin.Service")
	}
	return resolveAdminIntervention(ctx, s.wm, workflowID, sig)
}

// ResolveTaskWorkflowAdminIntervention is ResolveAdminIntervention for a node parked inside a task
// workflow (see EngineNodeDTO.TaskWorkflowID), resolved through the task workflow manager, the same
// one GetTaskWorkflowEngineStatus queries.
func (s *Service) ResolveTaskWorkflowAdminIntervention(ctx context.Context, taskWorkflowID string, sig workflow.AdminResolutionSignal) (nodeID string, err error) {
	if s.taskWm == nil {
		return "", fmt.Errorf("no task workflow manager registered for workflowadmin.Service")
	}
	return resolveAdminIntervention(ctx, s.taskWm, taskWorkflowID, sig)
}

// resolveAdminIntervention is the body both resolve methods share, run against whichever manager
// owns workflowID. It finds the node parked under sig.ActivationID (the requested step), confirms a
// GATEWAY isn't asked to COMPLETE, fills in sig.NodeID and sends the signal. It returns the node's
// ID in the workflow definition, only for the caller's audit record (see ResolveAdminIntervention).
//
// Core routes the signal by sig.ActivationID (EngineNodeDTO.StepID), which must name a node's
// current run: a resolve made against an earlier parking of a node is rejected here, and if it
// slips past this check core drops it.
//
// The parked check and the signal are not atomic: the manager's ResolveAdminIntervention is a
// fire-and-forget Temporal signal, and core drops a signal for a step that is no longer parked
// without reporting it. If two admins resolve the same step at once, both can pass the check and
// both get success, though only the first signal takes effect. We accept this because admin
// resolution is expected to be a single admin acting at a time, not concurrent. TODO: fix this
// properly in core with an acknowledged Temporal Update that rejects a step that is no longer
// parked, then map that rejection to ErrNodeNotParked so the stale request gets a 409.
func resolveAdminIntervention(ctx context.Context, mgr workflow.Manager, workflowID string, sig workflow.AdminResolutionSignal) (string, error) {
	resolver, ok := mgr.(workflow.AdminInterventionResolver)
	if !ok {
		return "", ErrAdminInterventionUnsupported
	}

	instance, err := mgr.GetStatus(ctx, workflowID)
	if err != nil {
		if errors.Is(err, workflow.ErrWorkflowNotFound) {
			return "", ErrEngineWorkflowNotFound
		}
		return "", fmt.Errorf("failed to verify step %s is parked on workflow %s: %w", sig.ActivationID, workflowID, err)
	}
	nodeID, node, ok := findParkedNode(instance.NodeInfo, sig.ActivationID)
	if !ok {
		return "", ErrNodeNotParked
	}
	if node.Type == workflow.NodeTypeGateway && sig.Action == workflow.AdminActionComplete {
		return "", ErrAdminActionUnsupportedForGateway
	}
	sig.NodeID = nodeID

	if err := resolver.ResolveAdminIntervention(ctx, workflowID, "", sig); err != nil {
		return "", fmt.Errorf("failed to resolve admin intervention for workflow %s node %s: %w", workflowID, nodeID, err)
	}
	return nodeID, nil
}

// findParkedNode finds the node whose current run is stepID and is parked in AWAITING_ADMIN. A
// node's earlier runs are not in nodeInfo, so an earlier step matches nothing. A scan is fine:
// nodeInfo is small.
func findParkedNode(nodeInfo map[string]*workflow.NodeInfo, stepID string) (nodeID string, node *workflow.NodeInfo, ok bool) {
	if stepID == "" {
		return "", nil, false
	}
	for id, n := range nodeInfo {
		if n.ActivationID == stepID && n.Status == workflow.NodeStatusAwaitingAdmin {
			return id, n, true
		}
	}
	return "", nil, false
}
