// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package cases

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/pagination"

	"github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/caseflow"
)

const (
	errUnauthorized  = "unauthorized"
	errForbiddenRole = "catalog role required"
	errCaseNotFound  = "case not found"
	errInvalidPaging = "invalid pagination parameters"
	errInvalidState  = "query param state must be " + caseflow.CaseInProgress + " or " + caseflow.CaseFinished
)

// CaseHandler serves a caller's case list and detail over HTTP, through a Service.
type CaseHandler struct {
	svc        *Service
	owners     OwnerResolver
	attributes []string // the cases.attributes keys the responses carry
	types      []string // the case types ?type= may name; ?type= is ignored when empty
}

// CaseHandlerOption configures a CaseHandler.
type CaseHandlerOption func(*CaseHandler)

// WithAttributes makes the responses carry the named top-level keys of each case's
// cases.attributes, as CaseSummary.Attributes, so a client can show one, such as
// attributes.traderCompany.name, as a column. Only the listed keys are returned; the
// host names the ones its callers may see. Without it no attributes are returned.
func WithAttributes(keys ...string) CaseHandlerOption {
	return func(h *CaseHandler) { h.attributes = slices.Clone(keys) }
}

// WithTypes makes the list take ?type=, which matches cases.type exactly, and names the
// types it may be. Core defines no types, so the host names its own, such as a trade
// flow's IMPORT and EXPORT. A type not listed is a bad request, as an unknown state is,
// rather than an empty list. Without it, or with no types, ?type= is ignored.
func WithTypes(types ...string) CaseHandlerOption {
	return func(h *CaseHandler) { h.types = slices.Clone(types) }
}

// NewCaseHandler creates a CaseHandler. roles is the catalog's Roles map, from catalog
// role to token role: a user holding the token role of any of its entries may use the
// case views, sees the cases their OU owns in those roles, and in each the tasks whose
// read.roles list a role their OU holds on it.
func NewCaseHandler(svc *Service, roles map[string]string, opts ...CaseHandlerOption) *CaseHandler {
	h := &CaseHandler{svc: svc, owners: NewOwnerResolver(roles)}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// CaseSummary is one row of the page HandleListCases returns.
type CaseSummary struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Type      string `json:"type,omitempty"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
	// Attributes are the keys of cases.attributes the handler was given through
	// WithAttributes that the case has. Left out when there are none.
	Attributes map[string]any `json:"attributes,omitempty"`
}

// CaseDetail is the response of HandleGetCase.
type CaseDetail struct {
	CaseSummary
	WorkflowNodes []WorkflowNode `json:"workflowNodes"`
}

// HandleListCases returns a page of the cases the caller's OU owns in a role their token
// holds (case_parties), as the task gate decides who may open their tasks. ?q= matches
// the case id or name, ignoring case, and ?state= the case state, which must be
// IN_PROGRESS or FINISHED. With WithTypes, ?type= matches the case type, which must be
// one of the types it names.
func (h *CaseHandler) HandleListCases(w http.ResponseWriter, r *http.Request) {
	owner, ok := h.requireCatalogRole(w, r)
	if !ok {
		return
	}
	offsetParam, limitParam, err := pagination.ParsePaginationParams(r)
	if err != nil {
		httputil.Error(w, r, http.StatusBadRequest, errInvalidPaging)
		return
	}
	offset, limit := pagination.ResolvePaginationParams(offsetParam, limitParam)
	filter := ListFilter{Query: strings.TrimSpace(r.URL.Query().Get("q"))}
	if state := r.URL.Query().Get("state"); state != "" {
		if state != caseflow.CaseInProgress && state != caseflow.CaseFinished {
			httputil.Error(w, r, http.StatusBadRequest, errInvalidState)
			return
		}
		filter.State = state
	}
	if caseType := r.URL.Query().Get("type"); caseType != "" && len(h.types) > 0 {
		if !slices.Contains(h.types, caseType) {
			httputil.Error(w, r, http.StatusBadRequest, "query param type must be one of "+strings.Join(h.types, ", "))
			return
		}
		filter.Type = caseType
	}

	cases, total, err := h.svc.List(r.Context(), owner, filter, offset, limit)
	if err != nil {
		httputil.InternalServerError(w, r, "failed to list cases", err)
		return
	}
	items := make([]CaseSummary, len(cases))
	for i, c := range cases {
		items[i] = toSummary(c, h.attributes)
	}
	httputil.JSON(w, http.StatusOK, pagination.NewPageResult(items, total, offset, limit))
}

// HandleGetCase returns the case its {id} path value names, if the caller's OU owns it
// (otherwise 404, as for a case that does not exist), plus the tasks of every flow on it
// that the caller may read: those whose task template's read.roles name a role their OU
// holds on the case.
func (h *CaseHandler) HandleGetCase(w http.ResponseWriter, r *http.Request) {
	owner, ok := h.requireCatalogRole(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	d, err := h.svc.Get(r.Context(), owner, id)
	if err != nil {
		if errors.Is(err, ErrCaseNotFound) {
			httputil.Error(w, r, http.StatusNotFound, errCaseNotFound)
			return
		}
		httputil.InternalServerError(w, r, "failed to get case", err, "caseId", id)
		return
	}
	httputil.JSON(w, http.StatusOK, CaseDetail{CaseSummary: toSummary(d.Case, h.attributes), WorkflowNodes: d.Nodes})
}

// requireCatalogRole returns the caller as an Owner (see OwnerResolver.OwnerOf). It writes
// the error response and returns false unless the caller is a user holding the token role
// of any catalog role. A machine client is authenticated but never reads cases as an
// owner, so it gets 403 rather than 401.
func (h *CaseHandler) requireCatalogRole(w http.ResponseWriter, r *http.Request) (Owner, bool) {
	p, ok := authn.FromContext(r.Context())
	if !ok {
		httputil.Error(w, r, http.StatusUnauthorized, errUnauthorized)
		return Owner{}, false
	}
	owner, ok := h.owners.OwnerOf(r.Context(), p)
	if !ok {
		httputil.Error(w, r, http.StatusForbidden, errForbiddenRole)
		return Owner{}, false
	}
	return owner, true
}

// toSummary presents c, with those of c's attributes named in attributeKeys.
func toSummary(c Case, attributeKeys []string) CaseSummary {
	s := CaseSummary{
		ID:        c.ID,
		State:     c.State,
		CreatedAt: c.CreatedAt.Format(time.RFC3339),
		UpdatedAt: c.UpdatedAt.Format(time.RFC3339),
	}
	if c.Name != nil {
		s.Name = *c.Name
	}
	if c.Type != nil {
		s.Type = *c.Type
	}
	for _, key := range attributeKeys {
		if v, ok := c.Attributes[key]; ok {
			if s.Attributes == nil {
				s.Attributes = map[string]any{}
			}
			s.Attributes[key] = v
		}
	}
	return s
}
