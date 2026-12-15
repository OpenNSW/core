// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package cases

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrCaseNotFound is returned when no cases row exists for an id, or the caller owns none.
var ErrCaseNotFound = errors.New("case not found")

// Case is one row of the generic cases table.
type Case struct {
	ID   string
	Name *string
	// Type is the kind of case, a value the host defines; nil when the case has none.
	Type      *string
	State     string
	CreatedAt time.Time
	UpdatedAt time.Time
	// Attributes are the case's cases.attributes: values about the case that the systems
	// its flows run on may see, such as the trader company's name. Never nil. A number is a
	// json.Number, exactly as stored.
	Attributes map[string]any
}

// Owner is who reads a case: an OU, by its handle, in any of a set of catalog roles. A
// case is theirs when case_parties records the OU in one of the roles on it.
type Owner struct {
	OUHandle string
	Roles    []string
}

// ListFilter narrows a case list. A zero field filters nothing.
type ListFilter struct {
	// Query matches cases whose id or name contains it, ignoring case. % and _ match
	// only themselves.
	Query string
	// State matches cases.state exactly.
	State string
	// Type matches cases.type exactly.
	Type string
}

// CaseRepository reads the cases an owner owns.
type CaseRepository interface {
	// ListCases returns one page of the cases owner owns that filter matches, newest
	// first, and their total.
	ListCases(ctx context.Context, owner Owner, filter ListFilter, offset, limit int) ([]Case, int64, error)
	// GetCase returns case id and those of owner.Roles, sorted, in which owner's OU holds
	// it, or ErrCaseNotFound when there are none.
	GetCase(ctx context.Context, owner Owner, id string) (*Case, []string, error)
}

type repository struct {
	db *sql.DB
}

// NewCaseRepository creates a CaseRepository on the app's shared *sql.DB.
func NewCaseRepository(db *sql.DB) CaseRepository {
	return &repository{db: db}
}

const caseColumns = `cases.id, cases.name, cases.type, cases.state, cases.created_at, cases.updated_at, cases.attributes`

// decodeAttributes reads a cases.attributes value. The column is a JSON object (its CHECK
// constraint says so); NULL and null are an empty map. A number is a json.Number, which
// keeps its text: a float64 would round an integer above 2^53 and reject one beyond its
// range, such as 1e400, that jsonb stores.
func decodeAttributes(raw []byte) (map[string]any, error) {
	attributes := map[string]any{}
	if len(raw) == 0 {
		return attributes, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&attributes); err != nil {
		return nil, err
	}
	// JSON null decodes to a nil map.
	if attributes == nil {
		attributes = map[string]any{}
	}
	return attributes, nil
}

// rolePlaceholders returns "$first,$first+1,..." for roles, and roles as arguments.
func rolePlaceholders(first int, roles []string) (string, []any) {
	marks := make([]string, len(roles))
	args := make([]any, len(roles))
	for i, role := range roles {
		marks[i] = fmt.Sprintf("$%d", first+i)
		args[i] = role
	}
	return strings.Join(marks, ","), args
}

// owned returns the condition that the case in cases is owner's, and its arguments: the
// OU handle, then each role, in placeholders numbered from first. Its text holds only
// placeholders, so a query may join it in; every value is bound.
func owned(first int, owner Owner) (string, []any) {
	roles, roleArgs := rolePlaceholders(first+1, owner.Roles)
	return fmt.Sprintf(`EXISTS (
	SELECT 1 FROM case_parties
	WHERE case_parties.case_id = cases.id AND case_parties.party_type = 'ou'
	AND case_parties.party_id = $%d AND case_parties.role IN (%s)
)`, first, roles), append([]any{owner.OUHandle}, roleArgs...)
}

// matching returns the WHERE condition for owner's cases that filter matches, and its
// arguments, in placeholders numbered from $1. Its text holds only placeholders.
func matching(owner Owner, filter ListFilter) (string, []any) {
	cond, args := owned(1, owner)
	conds := []string{cond}
	if filter.Query != "" {
		args = append(args, containsPattern(filter.Query))
		n := len(args)
		conds = append(conds, fmt.Sprintf(`(LOWER(cases.id) LIKE $%d ESCAPE '\' OR LOWER(cases.name) LIKE $%d ESCAPE '\')`, n, n))
	}
	if filter.State != "" {
		args = append(args, filter.State)
		conds = append(conds, fmt.Sprintf(`cases.state = $%d`, len(args)))
	}
	if filter.Type != "" {
		args = append(args, filter.Type)
		conds = append(conds, fmt.Sprintf(`cases.type = $%d`, len(args)))
	}
	return strings.Join(conds, " AND "), args
}

// containsPattern is the LIKE pattern, lower-cased, for text containing q, with \, % and
// _ escaped so they match only themselves.
func containsPattern(q string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(q))
	return "%" + escaped + "%"
}

func (r *repository) ListCases(ctx context.Context, owner Owner, filter ListFilter, offset, limit int) ([]Case, int64, error) {
	if owner.OUHandle == "" || len(owner.Roles) == 0 {
		return []Case{}, 0, nil
	}
	cond, args := matching(owner, filter)
	var total int64
	countQuery := `SELECT count(*) FROM cases WHERE ` + cond // #nosec G202 -- matching's text holds only numbered placeholders; every value is bound.
	if err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page := fmt.Sprintf("OFFSET $%d LIMIT $%d", len(args)+1, len(args)+2)
	// #nosec G202 -- matching's and page's texts hold only numbered placeholders; every value is bound.
	q := `
		SELECT ` + caseColumns + `
		FROM cases
		WHERE ` + cond + `
		ORDER BY cases.created_at DESC
		` + page + `
	`
	rows, err := r.db.QueryContext(ctx, q, append(args, offset, limit)...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	cases := []Case{}
	for rows.Next() {
		var c Case
		var attributes []byte
		if err := rows.Scan(&c.ID, &c.Name, &c.Type, &c.State, &c.CreatedAt, &c.UpdatedAt, &attributes); err != nil {
			return nil, 0, err
		}
		if c.Attributes, err = decodeAttributes(attributes); err != nil {
			return nil, 0, fmt.Errorf("case %s: attributes: %w", c.ID, err)
		}
		cases = append(cases, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return cases, total, nil
}

func (r *repository) GetCase(ctx context.Context, owner Owner, id string) (*Case, []string, error) {
	if owner.OUHandle == "" || len(owner.Roles) == 0 {
		return nil, nil, ErrCaseNotFound
	}
	roles, roleArgs := rolePlaceholders(3, owner.Roles)
	// One row per role the owner's OU holds on the case; none when it holds none.
	// #nosec G202 -- the query joins only numbered placeholders; every value is bound.
	q := `
		SELECT ` + caseColumns + `, case_parties.role
		FROM cases
		JOIN case_parties ON case_parties.case_id = cases.id
		WHERE cases.id = $1 AND case_parties.party_type = 'ou'
		AND case_parties.party_id = $2 AND case_parties.role IN (` + roles + `)
		ORDER BY case_parties.role
	`
	rows, err := r.db.QueryContext(ctx, q, append([]any{id, owner.OUHandle}, roleArgs...)...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var c *Case
	held := []string{}
	for rows.Next() {
		var row Case
		var attributes []byte
		var role string
		if err := rows.Scan(&row.ID, &row.Name, &row.Type, &row.State, &row.CreatedAt, &row.UpdatedAt, &attributes, &role); err != nil {
			return nil, nil, err
		}
		// The case's columns repeat on every role's row; the first one is read.
		if c == nil {
			if row.Attributes, err = decodeAttributes(attributes); err != nil {
				return nil, nil, fmt.Errorf("case %s: attributes: %w", row.ID, err)
			}
			c = &row
		}
		held = append(held, role)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if c == nil {
		return nil, nil, ErrCaseNotFound
	}
	return c, held, nil
}
