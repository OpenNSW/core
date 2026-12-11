// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package agency serves the case list and detail over the generic cases table, to the
// users of whichever deployment mounts it: an agency's officers, or the traders and CHAs
// of a single window. A user sees the cases their OU holds, in case_parties, in a catalog
// role their token carries. The package is named for the mode that first used it; nothing
// in it depends on agency mode.
package agency

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/pagination"
	"github.com/OpenNSW/core/taskflow/store"

	"github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/tasks"
)

const (
	errUnauthorized  = "unauthorized"
	errForbiddenRole = "catalog role required"
	errCaseNotFound  = "case not found"
	errInvalidPaging = "invalid pagination parameters"
	errInvalidState  = "invalid state: want IN_PROGRESS or FINISHED"
)

// The query parameters HandleListCases reads. Any other is refused, so a misspelt filter
// is a 400 rather than a list that silently isn't filtered.
const (
	paramOffset = "offset"
	paramLimit  = "limit"
	paramQuery  = "q"
	paramState  = "state"
)

var listParams = []string{paramOffset, paramLimit, paramQuery, paramState}

// TaskLister is the narrow surface CaseHandler needs from the task store: the tasks of a
// case whose task templates list, in read.roles, one of the catalog roles the caller
// holds. core's task store satisfies it. The roles must never be empty, or GetTasks would
// list every task of the case: requireCatalogRole admits no caller without one.
type TaskLister interface {
	// A non-nil error means the tasks could not be read, not that there are none.
	GetTasks(ctx context.Context, filter store.TaskFilter) ([]store.TaskRecord, error)
}

// CaseHandler serves the case list and detail to the users holding a catalog role, in
// any mode. Responses use the JSON field names of the applicant-facing case list and
// detail, so a client that renders those renders these cases without changes.
type CaseHandler struct {
	repo       CaseRepository
	tasks      TaskLister
	artifacts  *artifact.Set       // resolves each task's render config for its title
	tokenRoles map[string][]string // token role -> the catalog roles mapped to it
	// attributeFilters are the top-level attribute keys the list may filter on, each also a
	// query parameter it reads (see WithAttributeFilters).
	attributeFilters []string
}

// Option adjusts the CaseHandler NewCaseHandler builds.
type Option func(*CaseHandler)

// WithAttributeFilters lets the case list filter on each named top-level key of
// cases.attributes: with "flow", ?flow=EXPORT keeps the cases whose attributes.flow is
// "EXPORT". A key not named stays an unknown query parameter. Give each key an index on
// (attributes->>'key'), or its filter reads every case the caller owns. NewCaseHandler
// panics on a key CheckAttributeFilters refuses, so check keys read from configuration
// with it first.
func WithAttributeFilters(keys ...string) Option {
	return func(h *CaseHandler) { h.attributeFilters = append(h.attributeFilters, keys...) }
}

// CheckAttributeFilters returns why keys cannot be attribute filters, or nil: a key must
// be letters, digits and underscores, not starting with a digit, and must not be a query
// parameter the list already reads (offset, limit, q, state).
func CheckAttributeFilters(keys ...string) error {
	for _, key := range keys {
		if !attributeKeyPattern.MatchString(key) {
			return fmt.Errorf("attribute filter %q: want letters, digits and underscores, not starting with a digit", key)
		}
		if slices.Contains(listParams, key) {
			return fmt.Errorf("attribute filter %q: the case list already reads that query parameter", key)
		}
	}
	return nil
}

// NewCaseHandler creates a CaseHandler. roles is the catalog's Roles map, from
// catalog role to token role: a user holding the token role of any of its entries may
// use the case views, sees the cases their OU owns in those roles, and in each the tasks
// whose read.roles list one of them. An agency's catalog maps its officer roles; a single
// window's maps trader and cha, the roles its case_parties record a company's OU in.
func NewCaseHandler(repo CaseRepository, tasks TaskLister, artifacts *artifact.Set, roles map[string]string, opts ...Option) *CaseHandler {
	tokenRoles := make(map[string][]string, len(roles))
	for role, tokenRole := range roles {
		// An empty token role would match a caller whose roles hold an empty string.
		if tokenRole != "" {
			tokenRoles[tokenRole] = append(tokenRoles[tokenRole], role)
		}
	}
	h := &CaseHandler{repo: repo, tasks: tasks, artifacts: artifacts, tokenRoles: tokenRoles}
	for _, opt := range opts {
		opt(h)
	}
	if err := CheckAttributeFilters(h.attributeFilters...); err != nil {
		panic("agency: " + err.Error())
	}
	slices.Sort(h.attributeFilters)
	h.attributeFilters = slices.Compact(h.attributeFilters)
	return h
}

// CaseSummary is one row of the page HandleListCases returns.
type CaseSummary struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
	// Attributes are the case's cases.attributes, an object even when it has none, so a
	// client can show any of them, such as attributes.traderCompany.name, as a column.
	Attributes map[string]any `json:"attributes"`
}

// CaseDetail is the response of HandleGetCase.
type CaseDetail struct {
	CaseSummary
	WorkflowNodes []WorkflowNode `json:"workflowNodes"`
}

// WorkflowNode is one task of any workflow in the case, in the applicant-facing case
// detail's workflowNodes shape.
type WorkflowNode struct {
	// ID is the task's ID (one run of a TASK node), not the node's ID in the workflow definition.
	ID                   string               `json:"id"`
	CreatedAt            string               `json:"createdAt"`
	UpdatedAt            string               `json:"updatedAt"`
	WorkflowNodeTemplate WorkflowNodeTemplate `json:"workflowNodeTemplate"`
	State                string               `json:"state"`
	DependsOn            []string             `json:"depends_on"`
}

// WorkflowNodeTemplate carries a task's display name and type.
type WorkflowNodeTemplate struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Type        string `json:"type"`
}

// HandleListCases returns a page of the cases the caller's OU owns in a role
// their token holds (case_parties), as the task gate decides who may open their tasks.
// q keeps the cases whose id or name contains it, ignoring case, state the cases in that
// state, and each attribute filter (WithAttributeFilters) the cases whose attribute has
// that value; an empty value is no filter. The total counts the cases the filters keep.
func (h *CaseHandler) HandleListCases(w http.ResponseWriter, r *http.Request) {
	owner, ok := h.requireCatalogRole(w, r)
	if !ok {
		return
	}
	filter, msg := h.parseListFilter(r)
	if msg != "" {
		httputil.Error(w, r, http.StatusBadRequest, msg)
		return
	}
	offsetParam, limitParam, err := pagination.ParsePaginationParams(r)
	if err != nil {
		httputil.Error(w, r, http.StatusBadRequest, errInvalidPaging)
		return
	}
	offset, limit := pagination.ResolvePaginationParams(offsetParam, limitParam)

	cases, total, err := h.repo.ListCases(r.Context(), owner, filter, offset, limit)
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

// parseListFilter reads the list's filters from r's query. A non-empty msg is why the
// query was refused: a parameter HandleListCases doesn't read, one given more than once,
// or an unknown state.
func (h *CaseHandler) parseListFilter(r *http.Request) (ListFilter, string) {
	query := r.URL.Query()
	for name, values := range query {
		if !slices.Contains(listParams, name) && !slices.Contains(h.attributeFilters, name) {
			return ListFilter{}, fmt.Sprintf("unknown query parameter %q", name)
		}
		if len(values) > 1 {
			return ListFilter{}, fmt.Sprintf("query parameter %q given more than once", name)
		}
	}
	filter := ListFilter{Query: query.Get(paramQuery), State: query.Get(paramState)}
	if filter.State != "" && filter.State != caseflow.CaseInProgress && filter.State != caseflow.CaseFinished {
		return ListFilter{}, errInvalidState
	}
	for _, key := range h.attributeFilters {
		if value := query.Get(key); value != "" {
			if filter.Attributes == nil {
				filter.Attributes = map[string]string{}
			}
			filter.Attributes[key] = value
		}
	}
	return filter, ""
}

// HandleGetCase returns the case its {id} path value names, if the caller's OU owns it
// (otherwise 404, as for a case that does not exist), plus the tasks of every flow on it
// that the caller may read. A task is listed when its task template's read.roles name a
// catalog role the caller holds; one listing none is not.
func (h *CaseHandler) HandleGetCase(w http.ResponseWriter, r *http.Request) {
	owner, ok := h.requireCatalogRole(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")

	c, err := h.repo.GetCase(ctx, owner, id)
	if err != nil {
		if errors.Is(err, ErrCaseNotFound) {
			httputil.Error(w, r, http.StatusNotFound, errCaseNotFound)
			return
		}
		httputil.InternalServerError(w, r, "failed to get case", err, "caseId", id)
		return
	}
	// Every flow on the case files its tasks under the case ID.
	records, err := h.tasks.GetTasks(ctx, store.TaskFilter{CaseID: id, Roles: owner.Roles})
	if err != nil {
		httputil.InternalServerError(w, r, "failed to list case tasks", err, "caseId", id)
		return
	}
	nodes := make([]WorkflowNode, 0)
	for _, t := range records {
		if t.TaskType == "SYSTEM" {
			continue
		}
		nodes = append(nodes, toNode(t, tasks.Title(r.Context(), tasks.RenderConfigs(h.artifacts), t)))
	}
	httputil.JSON(w, http.StatusOK, CaseDetail{CaseSummary: toSummary(*c), WorkflowNodes: nodes})
}

// requireCatalogRole returns the caller as an Owner: their OU and the catalog roles their
// token holds, sorted. It writes the error response and returns false unless the caller
// is a user holding the token role of any catalog role. A machine client is authenticated
// but never a case user, so it gets 403 rather than 401. A user's roles come from their
// token, so they hold them in every case.
func (h *CaseHandler) requireCatalogRole(w http.ResponseWriter, r *http.Request) (Owner, bool) {
	p, ok := authn.FromContext(r.Context())
	if !ok {
		httputil.Error(w, r, http.StatusUnauthorized, errUnauthorized)
		return Owner{}, false
	}
	var roles []string
	if p.Kind == authn.KindUser {
		for _, tokenRole := range p.Roles {
			roles = append(roles, h.tokenRoles[tokenRole]...)
		}
	}
	if len(roles) == 0 {
		slog.WarnContext(r.Context(), "case access denied, no catalog role held")
		httputil.Error(w, r, http.StatusForbidden, errForbiddenRole)
		return Owner{}, false
	}
	slices.Sort(roles)
	return Owner{OUHandle: p.OUHandle, Roles: slices.Compact(roles)}, true
}

func toSummary(c Case) CaseSummary {
	s := CaseSummary{
		ID:         c.ID,
		State:      c.State,
		CreatedAt:  c.CreatedAt.Format(time.RFC3339),
		UpdatedAt:  c.UpdatedAt.Format(time.RFC3339),
		Attributes: c.Attributes,
	}
	if s.Attributes == nil {
		s.Attributes = map[string]any{}
	}
	if c.Name != nil {
		s.Name = *c.Name
	}
	return s
}

// toNode maps a task record to the node states a case's action list groups by: a
// task in none of the states listed below is IN_PROGRESS. This package keeps its own
// mapping so it can label states for its users. name is the node's title (see
// tasks.Title).
func toNode(t store.TaskRecord, name string) WorkflowNode {
	state := "IN_PROGRESS"
	switch t.State {
	case "COMPLETED", "FAILED", "QUEUED_EXTERNALLY", store.StateCancelled, store.StateOnHold:
		state = t.State
	}
	return WorkflowNode{
		ID:        t.TaskID,
		CreatedAt: t.CreatedAt.Format(time.RFC3339),
		UpdatedAt: t.UpdatedAt.Format(time.RFC3339),
		WorkflowNodeTemplate: WorkflowNodeTemplate{
			Name: name,
			Type: t.TaskType,
		},
		State:     state,
		DependsOn: []string{},
	}
}
