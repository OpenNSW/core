// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/OpenNSW/core/pagination"
)

// Service defines operations for company profile management.
type Service interface {
	// GetCompanyByID retrieves a company record by its ID.
	// Returns ErrCompanyNotFound if no record exists.
	GetCompanyByID(ctx context.Context, id string) (*Record, error)

	// GetCompanyByOUHandle retrieves a company record by its IdP organisational unit handle.
	// Returns ErrCompanyNotFound if no record exists.
	GetCompanyByOUHandle(ctx context.Context, ouHandle string) (*Record, error)

	// ListCompanies returns a paginated list of companies ordered by name, optionally filtered by
	// a role they hold and a case-insensitive substring match on Name.
	ListCompanies(ctx context.Context, filter ListFilter) (*ListResult, error)

	// UpdateCompany performs an append-only merge of data into the company's Data field.
	// New keys are added and existing keys are replaced only when explicitly provided.
	// Keys absent from data are never removed.
	// Returns ErrCompanyNotFound if the company does not exist.
	UpdateCompany(ctx context.Context, id string, data map[string]any) error

	// UpdateCompanyFields updates the mutable core fields (Name, OUHandle, Roles) of a company
	// record. Only fields set (non-nil) in fields are changed; the rest are left untouched. Roles
	// replace the company's roles as a whole; a blank role is refused.
	// Returns ErrCompanyNotFound if the company does not exist, or ErrOUHandleConflict if the
	// requested OUHandle is already used by another company.
	UpdateCompanyFields(ctx context.Context, id string, fields CompanyFieldsUpdate) error

	// ReplaceCompanyData replaces the company's entire Data field with the given JSON document.
	// Unlike UpdateCompany, this is not a merge: keys absent from data are removed. data must be
	// a valid JSON object. Returns ErrCompanyNotFound if the company does not exist.
	ReplaceCompanyData(ctx context.Context, id string, data json.RawMessage) error

	// UpsertCompany creates the company record if its ID does not exist, or replaces Name,
	// OUHandle, Roles, Data, and UpdatedAt if it does, in one atomic step that concurrent
	// callers can run safely, e.g. declarative bulk loading via `otc company apply`. Returns
	// ErrOUHandleConflict if OUHandle collides with a different company's existing OUHandle.
	// record's CreatedAt and UpdatedAt are set from the record stored.
	UpsertCompany(ctx context.Context, record *Record) error

	// Health checks if the service can reach its store.
	Health(ctx context.Context) error

	// CreateCompany creates a new company record. record's CreatedAt and UpdatedAt are set
	// from the record stored.
	CreateCompany(ctx context.Context, record *Record) error
}

type service struct {
	store store
}

// NewService creates a company service on db, a PostgreSQL database with the company_records
// table.
func NewService(db *sql.DB) Service {
	return newService(&postgresStore{db: db})
}

func newService(s store) Service {
	return &service{store: s}
}

func (s *service) GetCompanyByID(ctx context.Context, id string) (*Record, error) {
	if id == "" {
		return nil, ErrInvalidCompanyID
	}
	record, err := s.store.Get(ctx, id)
	return record, logGet(err, "id", id)
}

func (s *service) GetCompanyByOUHandle(ctx context.Context, ouHandle string) (*Record, error) {
	if ouHandle == "" {
		return nil, ErrInvalidCompanyID
	}
	record, err := s.store.GetByOUHandle(ctx, ouHandle)
	return record, logGet(err, "ou_handle", ouHandle)
}

// logGet logs the error of a lookup by key, and returns it.
func logGet(err error, key, value string) error {
	switch {
	case errors.Is(err, ErrCompanyNotFound):
		slog.Debug("company record not found", key, value)
	case err != nil:
		slog.Error("failed to fetch company record", key, value, "error", err)
	}
	return err
}

func (s *service) ListCompanies(ctx context.Context, filter ListFilter) (*ListResult, error) {
	offset, limit := pagination.ResolvePaginationParams(filter.Offset, filter.Limit)
	query := listQuery{Offset: offset, Limit: limit}
	if filter.Role != nil {
		query.Role = strings.TrimSpace(*filter.Role)
	}
	if filter.Name != nil {
		query.Name = strings.TrimSpace(*filter.Name)
	}

	items, total, err := s.store.List(ctx, query)
	if err != nil {
		slog.Error("failed to list company records", "error", err)
		return nil, err
	}
	result := pagination.NewPageResult(items, total, offset, limit)
	return &result, nil
}

func (s *service) UpdateCompany(ctx context.Context, id string, data map[string]any) error {
	if id == "" {
		return ErrInvalidCompanyID
	}
	if len(data) == 0 {
		return nil
	}
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("failed to marshal company data: %w", err)
	}
	return logWrite(s.store.MergeData(ctx, id, jsonBytes), "failed to update company data", id)
}

// logWrite logs err unless it is nil or one of the errors a caller acts on, and returns it.
func logWrite(err error, msg, id string) error {
	if err != nil && !errors.Is(err, ErrCompanyNotFound) && !errors.Is(err, ErrOUHandleConflict) {
		slog.Error(msg, "id", id, "error", err)
	}
	return err
}

func (s *service) UpdateCompanyFields(ctx context.Context, id string, fields CompanyFieldsUpdate) error {
	if id == "" {
		return ErrInvalidCompanyID
	}
	if fields.Name != nil && strings.TrimSpace(*fields.Name) == "" {
		return fmt.Errorf("company name cannot be empty")
	}
	if fields.OUHandle != nil && strings.TrimSpace(*fields.OUHandle) == "" {
		return fmt.Errorf("ou_handle cannot be empty")
	}
	if fields.Roles != nil {
		roles, err := normalizeRoles(*fields.Roles)
		if err != nil {
			return err
		}
		normalized := []string(roles)
		fields.Roles = &normalized
	}
	if fields.Name == nil && fields.OUHandle == nil && fields.Roles == nil {
		return nil
	}
	return logWrite(s.store.UpdateFields(ctx, id, fields), "failed to update company fields", id)
}

func (s *service) ReplaceCompanyData(ctx context.Context, id string, data json.RawMessage) error {
	if id == "" {
		return ErrInvalidCompanyID
	}
	if len(data) == 0 {
		data = json.RawMessage("{}")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return fmt.Errorf("company data must be a valid JSON object")
	}
	return logWrite(s.store.ReplaceData(ctx, id, data), "failed to replace company data", id)
}

func (s *service) Health(ctx context.Context) error {
	if err := s.store.Ping(ctx); err != nil {
		slog.Error("company service health check failed", "error", err)
		return fmt.Errorf("company service health check failed: %w", err)
	}
	return nil
}

// prepareWrite validates record for an insert or upsert and fills its defaults: OUHandle is
// the ID when empty, Data is {} when empty, and Roles are normalized.
func prepareWrite(record *Record) error {
	if record.ID == "" {
		return ErrInvalidCompanyID
	}
	if record.Name == "" {
		return fmt.Errorf("company name is required")
	}
	if record.OUHandle == "" {
		record.OUHandle = record.ID
	}
	if len(record.Data) == 0 {
		record.Data = json.RawMessage("{}")
	}
	roles, err := normalizeRoles(record.Roles)
	if err != nil {
		return err
	}
	record.Roles = roles
	return nil
}

func (s *service) UpsertCompany(ctx context.Context, record *Record) error {
	if err := prepareWrite(record); err != nil {
		return err
	}
	return logWrite(s.store.Upsert(ctx, record), "failed to upsert company record", record.ID)
}

func (s *service) CreateCompany(ctx context.Context, record *Record) error {
	if err := prepareWrite(record); err != nil {
		return err
	}
	return logWrite(s.store.Insert(ctx, record), "failed to create company record", record.ID)
}
