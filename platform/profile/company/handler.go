// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/pagination"

	"github.com/OpenNSW/core/platform/audit"
)

// Handler exposes company profile endpoints.
type Handler struct {
	svc   Service
	audit audit.Auditor
	// maxRequestBytes caps a company create or update request body.
	maxRequestBytes int64
}

// HandlerOption configures a Handler.
type HandlerOption func(*Handler)

// WithAuditor records each company create and update to a.
func WithAuditor(a audit.Auditor) HandlerOption {
	return func(h *Handler) { h.audit = a }
}

// WithMaxRequestBytes caps a create or update request body. The default is 1 MiB.
func WithMaxRequestBytes(n int64) HandlerOption {
	return func(h *Handler) { h.maxRequestBytes = n }
}

// NewHandler creates a new company HTTP handler. Without WithAuditor it records nothing.
func NewHandler(svc Service, opts ...HandlerOption) *Handler {
	h := &Handler{svc: svc, maxRequestBytes: 1 << 20}
	for _, opt := range opts {
		opt(h)
	}
	return h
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

// CreateCompanyRequest is the body of POST /companies. ID and Name are required. OUHandle
// defaults to the ID, Roles to none and Data to {}.
type CreateCompanyRequest struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	OUHandle string          `json:"ouHandle,omitempty"`
	Roles    []string        `json:"roles,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// UpdateCompanyRequest is the body of PATCH /companies/{id}. Each field is optional, but
// the body must give at least one: a field left out stays as it is, and a field given
// replaces the company's.
type UpdateCompanyRequest struct {
	Name     *string         `json:"name,omitempty"`
	OUHandle *string         `json:"ouHandle,omitempty"`
	Roles    *[]string       `json:"roles,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// HandleCreateCompany handles POST /companies. It responds 201 with the company created,
// 400 for an invalid body, and 409 when another company has its ID or OU handle.
func (h *Handler) HandleCreateCompany(w http.ResponseWriter, r *http.Request) {
	var req CreateCompanyRequest
	if err := httputil.DecodeJSON(w, r, h.maxRequestBytes, &req); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	record := &Record{ID: req.ID, Name: req.Name, OUHandle: req.OUHandle, Roles: req.Roles, Data: req.Data}
	err := h.svc.CreateCompany(r.Context(), record)
	h.auditWrite(r.Context(), audit.ActionCreate, record.ID, map[string]any{}, err)
	if err != nil {
		writeCompanyWriteError(w, r, "failed to create company", err)
		return
	}
	httputil.JSON(w, http.StatusCreated, record)
}

// HandleUpdateCompany handles PATCH /companies/{id}. It changes only the fields the body
// gives and responds 200 with the company as stored, 400 for an invalid body or one that
// gives no field, 404 when there is no such company, and 409 when another company has the
// OU handle.
func (h *Handler) HandleUpdateCompany(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req UpdateCompanyRequest
	if err := httputil.DecodeJSON(w, r, h.maxRequestBytes, &req); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	fields := updatedFields(req)
	if len(fields) == 0 {
		httputil.Error(w, r, http.StatusBadRequest, "no field to update")
		return
	}
	err := h.svc.UpdateCompanyFields(r.Context(), id, CompanyFieldsUpdate(req))
	h.auditWrite(r.Context(), audit.ActionUpdate, id, map[string]any{"fields": fields}, err)
	if err != nil {
		writeCompanyWriteError(w, r, "failed to update company", err)
		return
	}
	record, err := h.svc.GetCompanyByID(r.Context(), id)
	if err != nil {
		writeCompanyWriteError(w, r, "failed to read updated company", err)
		return
	}
	httputil.JSON(w, http.StatusOK, record)
}

// auditWrite records a company create or update, as a failure with its error when err is
// not nil. The actor is the one the request's token names.
func (h *Handler) auditWrite(ctx context.Context, action audit.Action, id string, metadata map[string]any, err error) {
	if h.audit == nil {
		return
	}
	if err != nil {
		metadata["error"] = err.Error()
	}
	h.audit.Audit(ctx, audit.Event{
		EventType:  AuditEvent,
		Action:     action,
		TargetType: AuditTarget,
		TargetID:   id,
		Failure:    err != nil,
		Metadata:   metadata,
	})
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
