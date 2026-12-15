// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package cases

import (
	"errors"
	"net/http"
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
	svc    *Service
	owners OwnerResolver
}

// NewCaseHandler creates a CaseHandler. roles is the catalog's Roles map, from catalog
// role to token role: a user holding the token role of any of its entries may use the
// case views, sees the cases their OU owns in those roles, and in each the tasks whose
// read.roles list a role their OU holds on it.
func NewCaseHandler(svc *Service, roles map[string]string) *CaseHandler {
	return &CaseHandler{svc: svc, owners: NewOwnerResolver(roles)}
}

// CaseSummary is one row of the page HandleListCases returns.
type CaseSummary struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Type      string `json:"type,omitempty"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// CaseDetail is the response of HandleGetCase.
type CaseDetail struct {
	CaseSummary
	WorkflowNodes []WorkflowNode `json:"workflowNodes"`
}

// HandleListCases returns a page of the cases the caller's OU owns in a role their token
// holds (case_parties), as the task gate decides who may open their tasks. ?q= matches
// the case id or name, ignoring case, and ?state= the case state, which must be
// IN_PROGRESS or FINISHED.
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

	cases, total, err := h.svc.List(r.Context(), owner, filter, offset, limit)
	if err != nil {
		httputil.InternalServerError(w, r, "failed to list cases", err)
		return
	}
	items := make([]CaseSummary, len(cases))
	for i, c := range cases {
		items[i] = toSummary(c)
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
	httputil.JSON(w, http.StatusOK, CaseDetail{CaseSummary: toSummary(d.Case), WorkflowNodes: d.Nodes})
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

func toSummary(c Case) CaseSummary {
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
	return s
}
