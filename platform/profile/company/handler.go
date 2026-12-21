// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/pagination"

	"github.com/OpenNSW/core/platform/audit"
)

// Handler exposes company profile endpoints, auditing every company create and update.
type Handler struct {
	svc   Service
	audit audit.Auditor
	// maxRequestBytes caps a company create or update request body.
	maxRequestBytes int64
}

// NewHandler creates a new company HTTP handler. A nil auditor records nothing.
// maxRequestBytes caps a company create or update request body.
func NewHandler(svc Service, auditor audit.Auditor, maxRequestBytes int64) *Handler {
	return &Handler{svc: svc, audit: auditor, maxRequestBytes: maxRequestBytes}
}

// HandleGetCompanies handles GET /companies.
// Optional query params: role (a role the company holds), name (substring, case-insensitive),
// offset, limit.
func (h *Handler) HandleGetCompanies(w http.ResponseWriter, r *http.Request) {
	filter := ListFilter{}
	if role := r.URL.Query().Get("role"); role != "" {
		filter.Role = &role
	}
	if name := r.URL.Query().Get("name"); name != "" {
		filter.Name = &name
	}

	offset, limit, err := pagination.ParsePaginationParams(r)
	if err != nil {
		slog.WarnContext(r.Context(), "invalid pagination parameters", "error", err)
		httputil.Error(w, r, http.StatusBadRequest, "invalid pagination parameters")
		return
	}
	filter.Offset = offset
	filter.Limit = limit

	result, err := h.svc.ListCompanies(r.Context(), filter)
	if err != nil {
		httputil.InternalServerError(w, r, "failed to retrieve companies", err)
		return
	}

	httputil.JSON(w, http.StatusOK, result)
}

// CreateCompanyRequest is the body of POST /admin/companies. ID, Name and OUHandle are
// required, and ID has the form validNewID checks. Roles default to none and Data to {}.
type CreateCompanyRequest struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	OUHandle string          `json:"ouHandle"`
	Roles    []string        `json:"roles,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// UpdateCompanyRequest is the body of PATCH /admin/companies/{id}. Each field is
// optional: a field left out stays as it is, and a field given replaces the company's.
type UpdateCompanyRequest struct {
	Name     *string         `json:"name,omitempty"`
	OUHandle *string         `json:"ouHandle,omitempty"`
	Roles    *[]string       `json:"roles,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// HandleCreateCompany handles POST /admin/companies. It responds 201 with the company
// created, 400 for an invalid body, and 409 when another company has its ID or OU handle.
func (h *Handler) HandleCreateCompany(w http.ResponseWriter, r *http.Request) {
	var req CreateCompanyRequest
	if err := httputil.DecodeJSON(w, r, h.maxRequestBytes, &req); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	id := strings.TrimSpace(req.ID)
	if id != "" && !validNewID(id) {
		httputil.Error(w, r, http.StatusBadRequest,
			"id must be lowercase letters and digits, joined by single hyphens")
		return
	}
	ouHandle := strings.TrimSpace(req.OUHandle)
	if ouHandle == "" {
		httputil.Error(w, r, http.StatusBadRequest, "ouHandle is required")
		return
	}
	record := &Record{ID: id, Name: req.Name, OUHandle: ouHandle, Roles: req.Roles, Data: req.Data}
	fields := createdFields(req)
	if err := h.svc.CreateCompany(r.Context(), record); err != nil {
		h.auditWrite(r.Context(), audit.ActionCreate, id, fields, err)
		writeCompanyWriteError(w, r, "failed to create company", err)
		return
	}
	h.auditWrite(r.Context(), audit.ActionCreate, record.ID, fields, nil)
	httputil.JSON(w, http.StatusCreated, record)
}

// HandleUpdateCompany handles PATCH /admin/companies/{id}. It changes only the fields
// the body gives and responds 200 with the company as stored, 400 for an invalid body, 404
// when there is no such company, and 409 when another company has the OU handle.
func (h *Handler) HandleUpdateCompany(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req UpdateCompanyRequest
	if err := httputil.DecodeJSON(w, r, h.maxRequestBytes, &req); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	fields := updatedFields(req)
	if err := h.svc.UpdateCompanyFields(r.Context(), id, CompanyFieldsUpdate(req)); err != nil {
		h.auditWrite(r.Context(), audit.ActionUpdate, id, fields, err)
		writeCompanyWriteError(w, r, "failed to update company", err)
		return
	}
	h.auditWrite(r.Context(), audit.ActionUpdate, id, fields, nil)
	record, err := h.svc.GetCompanyByID(r.Context(), id)
	if err != nil {
		writeCompanyWriteError(w, r, "failed to read updated company", err)
		return
	}
	httputil.JSON(w, http.StatusOK, record)
}

// auditWrite records an admin's company create or update, as a failure when err is not nil.
func (h *Handler) auditWrite(ctx context.Context, action audit.Action, id string, fields []string, err error) {
	if h.audit == nil {
		return
	}
	metadata := map[string]any{"fields": fields}
	if err != nil {
		metadata["error"] = err.Error()
	}
	e := audit.CompanyEvent(action, id, err != nil, metadata)
	e.ActorType = audit.ActorAdmin
	h.audit.Audit(ctx, e)
}

// createdFields names the fields a create request gives.
func createdFields(req CreateCompanyRequest) []string {
	fields := []string{"id", "name", "ouHandle"}
	if req.Roles != nil {
		fields = append(fields, "roles")
	}
	if req.Data != nil {
		fields = append(fields, "data")
	}
	return fields
}

// updatedFields names the fields an update request gives.
func updatedFields(req UpdateCompanyRequest) []string {
	fields := []string{}
	if req.Name != nil {
		fields = append(fields, "name")
	}
	if req.OUHandle != nil {
		fields = append(fields, "ouHandle")
	}
	if req.Roles != nil {
		fields = append(fields, "roles")
	}
	if req.Data != nil {
		fields = append(fields, "data")
	}
	return fields
}

// writeCompanyWriteError answers an error from writing a company: 400 for an invalid company,
// 404 for a missing one, 409 for a conflict with another company, and 500 otherwise.
func writeCompanyWriteError(w http.ResponseWriter, r *http.Request, logMessage string, err error) {
	switch {
	case errors.Is(err, ErrInvalidCompanyID):
		httputil.Error(w, r, http.StatusBadRequest, "company id is required")
	case errors.Is(err, ErrInvalidCompanyData), errors.Is(err, ErrBlankRole):
		httputil.Error(w, r, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrCompanyNotFound):
		httputil.Error(w, r, http.StatusNotFound, "company not found")
	case errors.Is(err, ErrCompanyConflict), errors.Is(err, ErrOUHandleConflict):
		httputil.Error(w, r, http.StatusConflict, err.Error())
	default:
		httputil.InternalServerError(w, r, logMessage, err)
	}
}
