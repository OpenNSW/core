// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/OpenNSW/core/pagination"
)

// Record represents a company's persisted profile.
type Record struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	OUHandle  string          `json:"ouHandle"`
	Roles     Roles           `json:"roles"`
	Data      json.RawMessage `json:"data"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// HasRole reports whether the company holds role.
func (r *Record) HasRole(role string) bool {
	return slices.Contains(r.Roles, role)
}

// Roles are the roles a company holds, such as the parts it may be picked for on a case. The
// deployment names them. It encodes as a JSON array, never null.
type Roles []string

// MarshalJSON encodes r as a JSON array, [] when it is empty.
func (r Roles) MarshalJSON() ([]byte, error) {
	if r == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(r))
}

// normalizeRoles returns roles with each role trimmed and duplicates dropped, in their first
// order, and never nil. It refuses a blank role with ErrBlankRole, and one holding a NUL
// character or invalid UTF-8 with ErrInvalidCompanyData.
func normalizeRoles(roles []string) (Roles, error) {
	out := make(Roles, 0, len(roles))
	for _, role := range roles {
		role = strings.TrimSpace(role)
		if role == "" {
			return nil, ErrBlankRole
		}
		if err := checkStorable("role", role); err != nil {
			return nil, err
		}
		if !slices.Contains(out, role) {
			out = append(out, role)
		}
	}
	return out, nil
}

// CompanyFieldsUpdate carries optional updates to a company's mutable fields, for use with
// Service.UpdateCompanyFields. A nil field means "leave unchanged"; a non-nil field's value fully
// replaces the current one.
type CompanyFieldsUpdate struct {
	Name     *string
	OUHandle *string
	Roles    *[]string
	// Data, when non-nil, replaces the company's data. It must be a JSON object.
	Data json.RawMessage
}

// ListFilter narrows the set returned by Service.ListCompanies. Nil fields mean "no filter".
type ListFilter struct {
	// Role filters to companies that hold the role when non-empty.
	Role *string
	// Name filters to companies whose name matches a case-insensitive substring when non-empty.
	Name   *string
	Offset *int
	Limit  *int
}

// Summary is the trimmed projection of a company returned by the list endpoint. It carries only
// the fields callers (e.g. a picker that lists companies by role) actually consume, so the response
// stays small and the storage shape of Record can evolve independently.
type Summary struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Roles Roles  `json:"roles"`
}

// ListResult is the pagination envelope returned by GET /companies.
type ListResult = pagination.Page[Summary]
