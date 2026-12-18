// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/pagination"
)

// Handler exposes company profile endpoints.
type Handler struct {
	svc Service
}

// NewHandler creates a new company HTTP handler.
func NewHandler(svc Service) *Handler {
	return &Handler{svc: svc}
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

// maxCompanyRequestBytes is the most a company create or update body may hold.
const maxCompanyRequestBytes = 1 << 20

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
	if err := httputil.DecodeJSON(w, r, maxCompanyRequestBytes, &req); err != nil {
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
	if err := h.svc.CreateCompany(r.Context(), record); err != nil {
		writeCompanyWriteError(w, r, "failed to create company", err)
		return
	}
	httputil.JSON(w, http.StatusCreated, record)
}

// HandleUpdateCompany handles PATCH /admin/companies/{id}. It changes only the fields
// the body gives and responds 200 with the company as stored, 400 for an invalid body, 404
// when there is no such company, and 409 when another company has the OU handle.
func (h *Handler) HandleUpdateCompany(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req UpdateCompanyRequest
	if err := httputil.DecodeJSON(w, r, maxCompanyRequestBytes, &req); err != nil {
		httputil.WriteDecodeError(w, r, err)
		return
	}
	if err := h.svc.UpdateCompanyFields(r.Context(), id, CompanyFieldsUpdate(req)); err != nil {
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
