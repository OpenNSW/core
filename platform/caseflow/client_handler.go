// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package caseflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/json/jsonpointer"

	"github.com/OpenNSW/core/platform/authn"
)

const (
	errWorkflowIDReq   = "workflowId is required"
	errFlowIDReq       = "flowId is required"
	errFlowNotFound    = "flow not found"
	errFailedToStart   = "failed to start flow"
	errFlowIDConflicts = "flowId is already started with different details"
)

// ClientStartRequest is the body HandleStart reads.
type ClientStartRequest struct {
	// WorkflowID is the workflow definition the flow runs, as ClientFlows lists it.
	WorkflowID string `json:"workflowId"`
	// FlowID names the flow, so a repeat of the same request is recognised. It is the
	// workflow instance ID in the engine.
	FlowID string `json:"flowId"`
	// Input is what the caller hands the flow: the application it reviews.
	Input json.RawMessage `json:"input"`
	// CallbackToken is the opaque token the caller expects the decision back on. It names
	// the caller's step, so the flow hands it back unchanged.
	CallbackToken string `json:"callbackToken"`
	// Attributes are values about the case, such as its applicant's name. A new flow stores
	// them in cases.attributes, and fills the columns ClientFlows.CaseColumns maps from
	// them.
	Attributes map[string]any `json:"attributes,omitempty"`
	// PriorFlowID, if set, is the ID the caller named this flow by before. When no flow is
	// recorded under FlowID, a flow recorded under PriorFlowID for the same case and
	// workflow is the one asked for, and is resumed instead of starting another (see
	// StartRequest.PriorWorkflowID).
	//
	// TODO: the EXTERNAL_REVIEW dispatch sends its task ID here, so a dispatch started
	// under the bare task ID and retried under "<taskId>-<workflowId>" resumes its flow.
	// Deprecate it, with VarNames.PriorFlowID, StartRequest.PriorWorkflowID and
	// Service.priorFlow, once no task dispatched before that change is still open.
	PriorFlowID string `json:"priorFlowId,omitempty"`
}

// ClientHandler serves the route another system starts a flow on: it creates the case if it
// is new, starts the flow, and records this deployment's own OU as an owner of the case.
// Only the flows ClientFlows lists for the calling client can be started. Starting a flow
// creates the case if it is new, so the route must be gated on a permission that only systems
// trusted to do that hold.
type ClientHandler struct {
	flows   *Service
	list    ClientFlows
	clients map[string]string // OAuth2 client id -> catalog client name
	// vars names the variables a client flow starts with: DefaultVarNames unless
	// WithVarNames names others.
	vars VarNames
	// maxRequestBytes caps a start request body, whose input carries the caller's case data.
	maxRequestBytes int64
}

// startBodyOptions is a start request's contract beyond DecodeJSON's defaults: a field it
// does not declare, and anything after the JSON value, are ignored.
var startBodyOptions = []httputil.DecodeOption{httputil.AllowUnknownFields(), httputil.AllowTrailingData()}

// VarNames are the names of the variables a client flow starts with, which its workflow
// reads them by.
type VarNames struct {
	// FlowID holds the flow ID.
	FlowID string
	// WorkflowID holds the workflow the flow runs.
	WorkflowID string
	// CaseID holds the case ID.
	CaseID string
	// Input holds the input the caller handed the flow.
	Input string
	// CallbackToken holds the token the caller expects the decision back on, when it sent
	// one.
	CallbackToken string
	// PriorFlowID holds the request's priorFlowId, when it sent one: the ID the caller
	// named the flow by before. It is saved with the flow's other variables. Optional:
	// blank leaves it out.
	//
	// TODO: deprecate with ClientStartRequest.PriorFlowID.
	PriorFlowID string
}

// DefaultVarNames names each variable after the start request field, or path parameter,
// that it holds.
var DefaultVarNames = VarNames{
	FlowID:        "flowId",
	WorkflowID:    "workflowId",
	CaseID:        "caseId",
	Input:         "input",
	CallbackToken: "callbackToken",
	PriorFlowID:   "priorFlowId",
}

// check refuses names that are blank, that two variables share, or that start with "_":
// the engine reserves those names for the variables it sets itself, such as
// workflow.VarCaseID. PriorFlowID may be blank.
func (n VarNames) check() error {
	seen := map[string]string{}
	for _, v := range []struct {
		field, name string
		optional    bool
	}{
		{"FlowID", n.FlowID, false},
		{"WorkflowID", n.WorkflowID, false},
		{"CaseID", n.CaseID, false},
		{"Input", n.Input, false},
		{"CallbackToken", n.CallbackToken, false},
		{"PriorFlowID", n.PriorFlowID, true},
	} {
		switch {
		case v.optional && v.name == "":
			continue
		case strings.TrimSpace(v.name) == "":
			return fmt.Errorf("caseflow: the %s variable name is required", v.field)
		case strings.HasPrefix(v.name, "_"):
			return fmt.Errorf("caseflow: the %s variable name %q starts with _, which the workflow engine reserves", v.field, v.name)
		case seen[v.name] != "":
			return fmt.Errorf("caseflow: the %s and %s variables are both named %q", seen[v.name], v.field, v.name)
		}
		seen[v.name] = v.field
	}
	return nil
}

// ClientHandlerOption configures a ClientHandler.
type ClientHandlerOption func(*ClientHandler)

// WithVarNames names the variables a client flow starts with: the names the deployment's
// workflows read them by. Every name but PriorFlowID must be set; each one set must differ
// from the others, and not start with "_".
func WithVarNames(names VarNames) ClientHandlerOption {
	return func(h *ClientHandler) { h.vars = names }
}

// NewClientHandler creates a ClientHandler. clients is the catalog's Clients map (name ->
// client id). maxRequestBytes caps a start request body. It returns an error when an option
// names a variable blank, gives two variables the same name, or names one starting with "_".
func NewClientHandler(flows *Service, list ClientFlows, clients map[string]string, maxRequestBytes int64, opts ...ClientHandlerOption) (*ClientHandler, error) {
	h := &ClientHandler{flows: flows, list: list, vars: DefaultVarNames, maxRequestBytes: maxRequestBytes}
	for _, opt := range opts {
		opt(h)
	}
	if err := h.vars.check(); err != nil {
		return nil, err
	}
	h.clients = make(map[string]string, len(clients))
	for name, id := range clients {
		h.clients[id] = name
	}
	return h, nil
}

// HandleStart starts a flow on the case its {caseId} path value names. Response: Flow.
//
// A flow the caller may not start answers 404, as one that does not exist would, so a
// caller can't learn which flows are listed for others; the reason is logged.
func (h *ClientHandler) HandleStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caseID := r.PathValue("caseId")
	var req ClientStartRequest
	if err := httputil.DecodeJSON(w, r, h.maxRequestBytes, &req, startBodyOptions...); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	switch {
	case req.WorkflowID == "":
		httputil.Error(w, r, http.StatusBadRequest, errWorkflowIDReq)
		return
	case req.FlowID == "":
		httputil.Error(w, r, http.StatusBadRequest, errFlowIDReq)
		return
	}

	flow, ok := h.allowed(ctx, req.WorkflowID, caseID)
	if !ok {
		httputil.Error(w, r, http.StatusNotFound, errFlowNotFound)
		return
	}

	vars, err := clientVars(h.vars, caseID, req)
	if err != nil {
		httputil.Error(w, r, http.StatusBadRequest, httputil.MsgInvalidBody)
		return
	}
	// The deployment's OU owns the case in the roles the flow's task reads (ClientFlows.Owner).
	// It is recorded with the flow, so a flow that is recorded is owned, and a retry of a
	// failed start finds both.
	f, err := h.flows.StartFlow(ctx, StartRequest{
		CaseID: caseID, TemplateID: flow.ID, WorkflowID: req.FlowID, PriorWorkflowID: req.PriorFlowID, Vars: vars, Owner: h.list.Owner,
		Case: caseInfo(req.Attributes, h.list.CaseColumns),
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidRequest):
			httputil.Error(w, r, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrConflict):
			httputil.Error(w, r, http.StatusConflict, errFlowIDConflicts)
		default:
			httputil.InternalServerError(w, r, errFailedToStart, err, "caseId", caseID, "flowId", req.FlowID)
		}
		return
	}
	httputil.JSON(w, http.StatusOK, f)
}

// allowed returns the listed flow workflowID names if the calling client may start it. It
// logs why when not.
func (h *ClientHandler) allowed(ctx context.Context, workflowID, caseID string) (ClientFlow, bool) {
	p, ok := authn.FromContext(ctx)
	if !ok || p.Kind != authn.KindClient {
		slog.WarnContext(ctx, "caseflow: client flow refused: caller is not a client", "workflowId", workflowID, "caseId", caseID)
		return ClientFlow{}, false
	}
	client, ok := h.clients[p.ClientID]
	if !ok {
		slog.WarnContext(ctx, "caseflow: client flow refused: client is not in the catalog", "clientId", p.ClientID, "workflowId", workflowID, "caseId", caseID)
		return ClientFlow{}, false
	}
	flow, ok := h.list.Find(workflowID, client)
	if !ok {
		reason := "workflow is not listed for this client"
		if !h.list.Enabled {
			reason = "the client flow list is off"
		}
		slog.WarnContext(ctx, "caseflow: client flow refused: "+reason, "client", client, "workflowId", workflowID, "caseId", caseID)
		return ClientFlow{}, false
	}
	return flow, true
}

// maxCaseNameLength is the most characters cases.name holds (varchar(255)).
const maxCaseNameLength = 255

// caseInfo is the CaseInfo for attrs: the attributes, and the name columns maps from them.
// Nil when attrs is empty. A name that is missing, not a string, blank or longer than
// maxCaseNameLength leaves the case's name as it is: a longer one would fail the write, and
// with it the flow's start.
func caseInfo(attrs map[string]any, columns map[string]string) *CaseInfo {
	if len(attrs) == 0 {
		return nil
	}
	info := &CaseInfo{Attributes: attrs}
	// TODO: the name is one attribute copied as it is. Make it configurable from several,
	// such as the applicant's name and the destination country.
	if pointer, ok := columns[CaseColumnName]; ok {
		if v, ok := jsonpointer.Get(attrs, pointer); ok {
			if name, ok := v.(string); ok {
				if name = strings.TrimSpace(name); utf8.RuneCountInString(name) <= maxCaseNameLength {
					info.Name = name
				}
			}
		}
	}
	return info
}

// clientVars seeds a client flow's variables under names: the flow ID, the workflow, the case
// ID, the input, and the callback token when the caller sent one. A workflow that calls back
// by the token then fails on the missing variable at the start, not on an empty token.
func clientVars(names VarNames, caseID string, req ClientStartRequest) (map[string]any, error) {
	var input any
	if len(req.Input) > 0 {
		if err := json.Unmarshal(req.Input, &input); err != nil {
			return nil, err
		}
	}
	vars := map[string]any{
		names.FlowID:     req.FlowID,
		names.WorkflowID: req.WorkflowID,
		names.CaseID:     caseID,
		names.Input:      input,
	}
	if req.CallbackToken != "" {
		vars[names.CallbackToken] = req.CallbackToken
	}
	if names.PriorFlowID != "" && req.PriorFlowID != "" {
		vars[names.PriorFlowID] = req.PriorFlowID
	}
	return vars, nil
}
