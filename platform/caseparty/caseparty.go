// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package caseparty records who holds which logical role on a case (case_parties), such
// as the OUs of the applicant's company and of an agent acting for it. A role is a
// catalog logical role name ("applicant", "agent", ...), so a new role needs no schema
// change. A case has at most one party per role.
//
// A party is named by its OU handle, the ouHandle claim of its users' tokens, so a
// caller's OU is matched against it directly. Task authorization asks it which roles the
// caller's OU holds on a task's case; the code that owns a case reads which OU holds a
// role from it.
package caseparty

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Party types: what party_id names.
const (
	TypeOU   = "ou"   // an OU handle: the ouHandle token claim
	TypeUser = "user" // a user ID
)

// Party is the holder of one role on a case: a row of case_parties.
type Party struct {
	CaseID string
	Role   string
	Type   string // party_type
	ID     string // party_id
	// AssignedBy is the user who gave the party its role, when one did.
	AssignedBy *string
	// CreatedAt is when the role was first given; Assign uses the current time when it is
	// zero. On a replacement the row keeps its created_at.
	CreatedAt time.Time
}

// Ref names a party by its type and id.
type Ref struct {
	Type string
	ID   string
}

// OU names the party that is the OU with this handle.
func OU(handle string) Ref {
	return Ref{Type: TypeOU, ID: handle}
}

// Execer runs a statement: a *sql.DB, or a *sql.Tx so the assignment commits with the
// write that caused it.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// upsert inserts a party, or on a case that already has one in the role replaces its
// party_type, party_id, assigned_by and updated_at, keeping created_at.
const upsert = `INSERT INTO case_parties (case_id, role, party_type, party_id, assigned_by, created_at, updated_at) ` +
	`VALUES ($1, $2, $3, $4, $5, $6, $7) ` +
	`ON CONFLICT (case_id, role) DO UPDATE SET party_type = EXCLUDED.party_type, party_id = EXCLUDED.party_id, ` +
	`assigned_by = EXCLUDED.assigned_by, updated_at = EXCLUDED.updated_at`

// Assign makes p the holder of p.Role on p.CaseID, replacing any earlier holder. db may
// be a transaction, so the assignment commits with the write that caused it.
func Assign(ctx context.Context, db Execer, p Party) error {
	if p.CaseID == "" || p.Role == "" || p.Type == "" || p.ID == "" {
		return fmt.Errorf("caseparty: case id, role, party type and party id are required")
	}
	now := time.Now().UTC()
	createdAt := p.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	var assignedBy any
	if p.AssignedBy != nil {
		assignedBy = *p.AssignedBy
	}
	if _, err := db.ExecContext(ctx, upsert, p.CaseID, p.Role, p.Type, p.ID, assignedBy, createdAt, now); err != nil {
		return fmt.Errorf("caseparty: assign %q on case %s: %w", p.Role, p.CaseID, err)
	}
	return nil
}

// Repository reads case parties.
type Repository struct {
	db *sql.DB
}

// NewRepository returns a Repository backed by db.
func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

// RolesOf reports the roles any of parties holds on the case. A case that does not exist,
// or has no matching party, holds none: the map is empty, not an error, so a caller is
// denied rather than failed.
func (r *Repository) RolesOf(ctx context.Context, caseID string, parties ...Ref) (map[string]bool, error) {
	roles := map[string]bool{}
	if caseID == "" || len(parties) == 0 {
		return roles, nil
	}
	args := make([]any, 0, 1+2*len(parties))
	args = append(args, caseID)
	match := make([]string, 0, len(parties))
	for _, p := range parties {
		match = append(match, fmt.Sprintf("(party_type = $%d AND party_id = $%d)", len(args)+1, len(args)+2))
		args = append(args, p.Type, p.ID)
	}
	q := `SELECT role FROM case_parties WHERE case_id = $1 AND (` + strings.Join(match, " OR ") + `)` // #nosec G202 -- the query joins only numbered placeholders; every value is bound.
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("caseparty: roles on case %s: %w", caseID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var role string
		if err := rows.Scan(&role); err != nil {
			return nil, fmt.Errorf("caseparty: roles on case %s: %w", caseID, err)
		}
		roles[role] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("caseparty: roles on case %s: %w", caseID, err)
	}
	return roles, nil
}

// HolderOf returns the party that holds role on the case, or nil when none does, including
// when the case does not exist. A role has at most one holder (case_parties' key is the case
// and the role).
func (r *Repository) HolderOf(ctx context.Context, caseID, role string) (*Ref, error) {
	var ref Ref
	err := r.db.QueryRowContext(ctx,
		`SELECT party_type, party_id FROM case_parties WHERE case_id = $1 AND role = $2`, caseID, role,
	).Scan(&ref.Type, &ref.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("caseparty: holder of %q on case %s: %w", role, caseID, err)
	}
	return &ref, nil
}
