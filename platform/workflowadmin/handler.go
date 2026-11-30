// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package workflowadmin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/taskflow/store"
	workflow "github.com/OpenNSW/core/workflow"

	"github.com/OpenNSW/core/platform/audit"
	"github.com/OpenNSW/core/platform/authn"
)

const (
	errUnauthorized       = "unauthorized"
	errWorkflowIDRequired = "workflow ID is required"
	errWorkflowNotFound   = "workflow execution not found"
	errStepIDRequired     = "step ID is required"
	errInvalidAdminAction = "action must be one of RETRY, COMPLETE, ABORT"
	errReasonRequired     = "reason is required"
	errCaseIDRequired     = "case ID is required"
	errCaseNotFound       = "case not found"
)

// validAdminActions maps the wire-format action string onto the core/workflow constant, and
// doubles as the allowlist HandleResolveAdminIntervention validates against.
var validAdminActions = map[string]workflow.AdminResolutionAction{
	string(workflow.AdminActionRetry):    workflow.AdminActionRetry,
	string(workflow.AdminActionComplete): workflow.AdminActionComplete,
	string(workflow.AdminActionAbort):    workflow.AdminActionAbort,
}

// Handler serves the admin routes on svc and cases, auditing every read and override.
type Handler struct {
	svc   *Service
	cases *CaseService
	audit audit.Auditor
	// maxRequestBytes caps a resolve or force-park request body.
	maxRequestBytes int64
}

// NewHandler creates a Handler. A nil auditor records nothing. maxRequestBytes caps a
// resolve or force-park request body.
func NewHandler(svc *Service, cases *CaseService, auditor audit.Auditor, maxRequestBytes int64) *Handler {
	return &Handler{svc: svc, cases: cases, audit: auditor, maxRequestBytes: maxRequestBytes}
}

// HandleGetCase returns the case its {id} path value names: any case, with no ownership
// check, whichever service opened it, since every case shares the one ID space.
// Every task on it is listed whatever its read roles, and its flows by workflow ID, which
// an admin opens with HandleGetWorkflowEngineStatus.
//
// Gated at the route on the admin read scope, the same scope as the engine-status routes.
func (h *Handler) HandleGetCase(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok := authn.FromContext(ctx); !ok {
		httputil.Error(w, r, http.StatusUnauthorized, errUnauthorized)
		return
	}
	id := r.PathValue("id")
	if id == "" {
		httputil.Error(w, r, http.StatusBadRequest, errCaseIDRequired)
		return
	}

	detail, err := h.cases.GetCaseDetail(ctx, id)
	if err != nil {
		if errors.Is(err, ErrCaseNotFound) {
			httputil.Error(w, r, http.StatusNotFound, errCaseNotFound)
			return
		}
		httputil.InternalServerError(w, r, "failed to retrieve case", err)
		return
	}
	h.auditEvent(ctx, audit.ConsignmentEvent(audit.ActionRead, id, false, map[string]any{"view": "admin-case"}))
	httputil.JSON(w, http.StatusOK, detail)
}

// HandleGetWorkflowEngineStatus serves the engine status of the workflow its {id} path
// value names. {id} is a workflow ID: one of a case's flows (see the flows of the
// admin case view) or a child workflow of one (a node's child_workflow_ids).
// Returns that workflow's raw engine state (per-node status straight from the workflow
// manager, e.g. RUNNING/COMPLETED/AWAITING_ADMIN) — an ops/admin view distinct from the
// applicant- and officer-facing case views, which reflect task-store/business state instead.
//
// Gated at the route on the admin read scope, not on the scope applicants read their own
// cases with — this performs no per-case ownership
// check, so any caller holding the admin scope can view any workflow's engine state
// by design.
func (h *Handler) HandleGetWorkflowEngineStatus(w http.ResponseWriter, r *http.Request) {
	h.handleEngineStatus(w, r, "engine-status", true, h.svc.GetEngineStatus)
}

// HandleGetTaskWorkflowEngineStatus serves the engine status of the task workflow its {id} path
// value names. {id} is a task workflow's own workflow ID (see EngineNodeDTO.TaskWorkflowID,
// surfaced by HandleGetWorkflowEngineStatus on the TASK node that spawned it) — a separate ID
// space and workflow.Manager from the flow/child-workflow IDs HandleGetWorkflowEngineStatus
// queries. Gated at the route on the admin read scope.
func (h *Handler) HandleGetTaskWorkflowEngineStatus(w http.ResponseWriter, r *http.Request) {
	h.handleEngineStatus(w, r, "task-workflow-engine-status", false, h.svc.GetTaskWorkflowEngineStatus)
}

// handleEngineStatus is the common request/response handling shared by
// HandleGetWorkflowEngineStatus and HandleGetTaskWorkflowEngineStatus — they differ only in
// which Service method resolves {id} into an *EngineStatusDTO, the audit "view" label, and
// whether the target comes from the flow variables.
func (h *Handler) handleEngineStatus(
	w http.ResponseWriter, r *http.Request,
	view string,
	flowAudit bool,
	fetch func(ctx context.Context, id string) (*EngineStatusDTO, error),
) {
	ctx := r.Context()
	if _, ok := authn.FromContext(ctx); !ok {
		httputil.Error(w, r, http.StatusUnauthorized, errUnauthorized)
		return
	}
	id := r.PathValue("id")
	if id == "" {
		httputil.Error(w, r, http.StatusBadRequest, errWorkflowIDRequired)
		return
	}

	status, err := fetch(ctx, id)
	if err != nil {
		if errors.Is(err, ErrEngineWorkflowNotFound) {
			httputil.Error(w, r, http.StatusNotFound, errWorkflowNotFound)
			return
		}
		httputil.InternalServerError(w, r, "failed to retrieve "+view, err)
		return
	}

	event := audit.ConsignmentEvent(audit.ActionRead, id, false, map[string]any{"view": view})
	if flowAudit {
		caseID, _ := status.GlobalVariables[workflow.VarCaseID].(string)
		h.auditFlowEventWithCaseID(ctx, event, caseID)
	} else {
		h.auditTaskWorkflowEvent(ctx, event)
	}
	httputil.JSON(w, http.StatusOK, status)
}

// ResolveAdminInterventionRequest is the request body for HandleResolveAdminIntervention.
//
// GlobalVariablesPatch is a patch, not the full variable set: dotted paths (e.g.
// "review.outcome") mapped to the values to write, applied before RETRY re-runs the node or
// COMPLETE marks it done. A map value is merged into an existing map at that path and any other
// value replaces it. Variables it doesn't name are untouched, and what it writes is
// workflow-wide, so it affects later nodes too.
type ResolveAdminInterventionRequest struct {
	Action               string         `json:"action"`
	GlobalVariablesPatch map[string]any `json:"global_variables_patch,omitempty"`
	Reason               string         `json:"reason"`
}

// HandleResolveAdminIntervention resolves the parked step its {id} and {stepId} path values
// name. {id} is the ID of the workflow instance containing the node: one of a case's flows or a
// child-branch workflow (a node's child_workflow_ids). {stepId}
// is the parked node's step_id from that workflow's engine status: it names that one parking, so a
// resolve sent after the node was resolved and parked again is rejected (409). A node inside a
// task workflow is resolved through HandleResolveTaskWorkflowAdminIntervention instead.
//
// Requires the admin write scope at the route: resolving can change workflow data
// (GlobalVariablesPatch) or force a path the interpreter didn't choose (Complete/Abort).
func (h *Handler) HandleResolveAdminIntervention(w http.ResponseWriter, r *http.Request) {
	h.handleResolveAdminIntervention(w, r, "admin-resolve", h.svc.ResolveAdminIntervention, h.auditFlowEvent)
}

// HandleResolveTaskWorkflowAdminIntervention resolves the parked task workflow step its {id}
// and {stepId} path values name. {id} is a task workflow's own workflow ID
// (a TASK node's task_workflow_id) — a separate ID space and workflow.Manager from the
// flow/child-workflow IDs HandleResolveAdminIntervention takes, the same split as the two
// engine-status routes. Otherwise identical, and gated on the same scope.
func (h *Handler) HandleResolveTaskWorkflowAdminIntervention(w http.ResponseWriter, r *http.Request) {
	h.handleResolveAdminIntervention(w, r, "task-workflow-admin-resolve", h.svc.ResolveTaskWorkflowAdminIntervention, h.auditTaskWorkflowEvent)
}

// handleResolveAdminIntervention is the request handling the two resolve routes share; they differ
// in which Service method resolves {id}, the audit "view" label, and the audit target resolver.
func (h *Handler) handleResolveAdminIntervention(
	w http.ResponseWriter, r *http.Request,
	view string,
	resolve func(ctx context.Context, workflowID string, sig workflow.AdminResolutionSignal) (nodeID string, err error),
	recordAudit func(context.Context, audit.Event),
) {
	ctx := r.Context()
	if _, ok := authn.FromContext(ctx); !ok {
		httputil.Error(w, r, http.StatusUnauthorized, errUnauthorized)
		return
	}
	workflowID := r.PathValue("id")
	stepID := r.PathValue("stepId")
	if workflowID == "" {
		httputil.Error(w, r, http.StatusBadRequest, errWorkflowIDRequired)
		return
	}
	if stepID == "" {
		httputil.Error(w, r, http.StatusBadRequest, errStepIDRequired)
		return
	}

	var req ResolveAdminInterventionRequest
	// DecodeJSON refuses unknown fields: a patch sent under a wrong key would otherwise be
	// dropped while the action still succeeded.
	if err := httputil.DecodeJSON(w, r, h.maxRequestBytes, &req); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	action, ok := validAdminActions[req.Action]
	if !ok {
		httputil.Error(w, r, http.StatusBadRequest, errInvalidAdminAction)
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		httputil.Error(w, r, http.StatusBadRequest, errReasonRequired)
		return
	}

	auditFail := func(errMsg string) {
		recordAudit(ctx, audit.ConsignmentEvent(audit.ActionUpdate, workflowID, true, map[string]any{
			"view":   view,
			"stepId": stepID,
			"action": req.Action,
			"error":  errMsg,
		}))
	}

	sig := workflow.AdminResolutionSignal{
		ActivationID:           stepID,
		Action:                 action,
		WorkflowVariablesPatch: req.GlobalVariablesPatch,
		Reason:                 req.Reason,
	}
	nodeID, err := resolve(ctx, workflowID, sig)
	if err != nil {
		switch {
		case errors.Is(err, ErrEngineWorkflowNotFound):
			auditFail(errWorkflowNotFound)
			httputil.Error(w, r, http.StatusNotFound, errWorkflowNotFound)
		case errors.Is(err, ErrNodeNotParked):
			auditFail(err.Error())
			httputil.Error(w, r, http.StatusConflict, err.Error())
		case errors.Is(err, ErrAdminActionUnsupportedForGateway):
			auditFail(err.Error())
			httputil.Error(w, r, http.StatusBadRequest, err.Error())
		default:
			auditFail(err.Error())
			httputil.InternalServerError(w, r, "failed to resolve admin intervention", err)
		}
		return
	}

	recordAudit(ctx, audit.ConsignmentEvent(audit.ActionUpdate, workflowID, false, map[string]any{
		"view":   view,
		"stepId": stepID,
		"nodeId": nodeID,
		"action": req.Action,
		"reason": req.Reason,
	}))
	w.WriteHeader(http.StatusNoContent)
}

// ForceParkRequest is the request body for HandleForceParkTaskNode.
type ForceParkRequest struct {
	Reason string `json:"reason"`
}

// HandleForceParkTaskNode force-parks the TASK node its {id} and {stepId} path values name.
// {id} is the workflow instance containing the node, one of a case's flows or a
// child-branch workflow, and {stepId} is the node's step_id from that workflow's engine status. The
// node must be a TASK waiting on its task; the task is closed and the node moved to AWAITING_ADMIN
// (see Service.ForceParkTaskNode), after which the resolve route applies.
//
// Requires the admin write scope, as resolve does: it takes a task away from the applicant or
// officer working on it.
func (h *Handler) HandleForceParkTaskNode(w http.ResponseWriter, r *http.Request) {
	h.handleForcePark(w, r, "admin-force-park", h.svc.ForceParkTaskNode, h.auditFlowEvent)
}

// HandleForceParkTaskWorkflowStep force-parks the task workflow step its {id} and {stepId} path
// values name. {id} is a task workflow's own workflow ID (a TASK node's task_workflow_id) and
// {stepId} is one of its steps. The step is moved to AWAITING_ADMIN and the task stays open
// (see Service.ForceParkTaskWorkflowStep); the task workflow's resolve route applies after.
// Gated on the same scope as HandleForceParkTaskNode.
func (h *Handler) HandleForceParkTaskWorkflowStep(w http.ResponseWriter, r *http.Request) {
	h.handleForcePark(w, r, "task-workflow-admin-force-park", h.svc.ForceParkTaskWorkflowStep, h.auditTaskWorkflowEvent)
}

// handleForcePark is the request handling the two force-park routes share; they differ only in
// which Service method parks the step, the audit "view" label, and the audit target resolver.
func (h *Handler) handleForcePark(
	w http.ResponseWriter, r *http.Request,
	view string,
	forcePark func(ctx context.Context, workflowID, stepID, reason string) (nodeID string, err error),
	recordAudit func(context.Context, audit.Event),
) {
	ctx := r.Context()
	if _, ok := authn.FromContext(ctx); !ok {
		httputil.Error(w, r, http.StatusUnauthorized, errUnauthorized)
		return
	}
	workflowID := r.PathValue("id")
	stepID := r.PathValue("stepId")
	if workflowID == "" {
		httputil.Error(w, r, http.StatusBadRequest, errWorkflowIDRequired)
		return
	}
	if stepID == "" {
		httputil.Error(w, r, http.StatusBadRequest, errStepIDRequired)
		return
	}

	var req ForceParkRequest
	if err := httputil.DecodeJSON(w, r, h.maxRequestBytes, &req); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		httputil.Error(w, r, http.StatusBadRequest, errReasonRequired)
		return
	}

	auditFail := func(errMsg string) {
		recordAudit(ctx, audit.ConsignmentEvent(audit.ActionUpdate, workflowID, true, map[string]any{
			"view":   view,
			"stepId": stepID,
			"error":  errMsg,
		}))
	}

	nodeID, err := forcePark(ctx, workflowID, stepID, req.Reason)
	if err != nil {
		switch {
		case errors.Is(err, ErrEngineWorkflowNotFound):
			auditFail(errWorkflowNotFound)
			httputil.Error(w, r, http.StatusNotFound, errWorkflowNotFound)
		case errors.Is(err, ErrNodeNotWaiting):
			auditFail(err.Error())
			httputil.Error(w, r, http.StatusConflict, ErrNodeNotWaiting.Error())
		case errors.Is(err, ErrForceParkUnsupportedNodeType):
			auditFail(err.Error())
			httputil.Error(w, r, http.StatusBadRequest, err.Error())
		default:
			auditFail(err.Error())
			httputil.InternalServerError(w, r, "failed to force-park node; please retry", err)
		}
		return
	}

	recordAudit(ctx, audit.ConsignmentEvent(audit.ActionUpdate, workflowID, false, map[string]any{
		"view":   view,
		"stepId": stepID,
		"nodeId": nodeID,
		"reason": req.Reason,
	}))
	w.WriteHeader(http.StatusNoContent)
}

// auditTaskWorkflowEvent resolves a task workflow's case from its persisted task record.
// Task-workflow variables do not reliably carry the case ID. A missing record leaves
// the target empty while retaining the workflow ID and the operation's original result.
func (h *Handler) auditTaskWorkflowEvent(ctx context.Context, e audit.Event) {
	if h.audit == nil {
		return
	}
	caseID := ""
	if h.svc.taskStore != nil {
		record, err := h.svc.taskStore.GetTaskByWorkflowID(ctx, e.TargetID)
		switch {
		case err == nil:
			caseID = record.CaseID
		case !errors.Is(err, store.ErrTaskNotFound):
			slog.WarnContext(ctx, "workflowadmin: case unavailable for task workflow audit", "workflowId", e.TargetID, "error", err)
		}
	}
	h.auditFlowEventWithCaseID(ctx, e, caseID)
}

// auditFlowEvent resolves the case for a flow/child-workflow mutation audit. The extra
// status read is best-effort: the mutation's result must survive a lookup failure or a
// workflow that has already closed. Engine-status reads reuse their existing snapshot instead.
func (h *Handler) auditFlowEvent(ctx context.Context, e audit.Event) {
	if h.audit == nil {
		return
	}
	caseID := ""
	if h.svc.wm != nil {
		if instance, err := h.svc.wm.GetStatus(ctx, e.TargetID); err == nil && instance != nil {
			caseID, _ = instance.WorkflowVariables[workflow.VarCaseID].(string)
		}
	}
	h.auditFlowEventWithCaseID(ctx, e, caseID)
}

// auditFlowEventWithCaseID keeps a flow or task-workflow address in metadata and targets the case.
// An unknown case stays empty rather than being mislabeled with a flow/child-workflow ID.
func (h *Handler) auditFlowEventWithCaseID(ctx context.Context, e audit.Event, caseID string) {
	if h.audit == nil {
		return
	}
	workflowID := e.TargetID
	e.TargetID = caseID
	if e.Metadata == nil {
		e.Metadata = make(map[string]any)
	}
	e.Metadata["workflowId"] = workflowID
	if caseID == "" {
		e.Metadata["targetResolutionError"] = "the workflow's case could not be resolved"
		slog.WarnContext(ctx, "workflow audit target could not be resolved", "workflowId", workflowID)
	}
	h.auditEvent(ctx, e)
}

func (h *Handler) auditEvent(ctx context.Context, e audit.Event) {
	if h.audit != nil {
		h.audit.Audit(ctx, e)
	}
}
