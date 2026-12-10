// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package agency

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ErrCaseNotFound is returned when no cases row exists for an id, or the caller owns none.
var ErrCaseNotFound = errors.New("case not found")

// Case is one row of the generic cases table.
type Case struct {
	ID        string
	Name      *string
	State     string
	CreatedAt time.Time
	UpdatedAt time.Time
	// Attributes are the case's cases.attributes: values about the case that the systems
	// its flows run on may see, such as the trader company's name. Never nil.
	Attributes map[string]any
}

// caseColumns are the cases columns a Case is scanned from, in scanCase's order.
const caseColumns = "id, name, state, created_at, updated_at, attributes"

// rowScanner is the Scan of a *sql.Row or *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanCase reads one row of caseColumns. cases.attributes is a JSON object (its CHECK
// constraint says so), decoded into Attributes; NULL or {} is an empty map.
func scanCase(row rowScanner) (Case, error) {
	var c Case
	var attributes []byte
	if err := row.Scan(&c.ID, &c.Name, &c.State, &c.CreatedAt, &c.UpdatedAt, &attributes); err != nil {
		return Case{}, err
	}
	c.Attributes = map[string]any{}
	if len(attributes) > 0 {
		if err := json.Unmarshal(attributes, &c.Attributes); err != nil {
			return Case{}, fmt.Errorf("case %s: attributes: %w", c.ID, err)
		}
		// JSON null decodes to a nil map.
		if c.Attributes == nil {
			c.Attributes = map[string]any{}
		}
	}
	return c, nil
}

// Owner is who reads a case: an OU, by its handle, in any of a set of catalog roles. A
// case is theirs when case_parties records the OU in one of the roles on it.
type Owner struct {
	OUHandle string
	Roles    []string
}

// ListFilter narrows a case list. Its zero value lists every case the owner owns.
type ListFilter struct {
	// Query, when set, keeps the cases whose id or name contains it, ignoring case. Its
	// % and _ are matched as themselves, not as LIKE wildcards.
	Query string
	// State, when set, keeps the cases in it: caseflow.CaseInProgress or CaseFinished.
	State string
	// Attributes keeps the cases whose cases.attributes has each key at its value, compared
	// as text: {"flow": "EXPORT"} keeps the cases whose attributes.flow is "EXPORT". Each key
	// is a top-level key matching attributeKeyPattern.
	Attributes map[string]string
}

// attributeKeyPattern is what an attribute filter's key must be. The key is written into
// the query, not bound, so that an index on (attributes->>'key') can serve it; the pattern
// keeps quotes and every other character that could change the query out of it.
var attributeKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CaseRepository reads the cases an owner owns.
type CaseRepository interface {
	// ListCases returns one page of the cases owner owns that filter keeps, newest first,
	// and the total filter keeps.
	ListCases(ctx context.Context, owner Owner, filter ListFilter, offset, limit int) ([]Case, int64, error)
	// GetCase returns case id if owner owns it, else ErrCaseNotFound.
	GetCase(ctx context.Context, owner Owner, id string) (*Case, error)
}

type repository struct {
	db *sql.DB
}

// NewCaseRepository creates a CaseRepository on the app's shared *sql.DB.
func NewCaseRepository(db *sql.DB) CaseRepository {
	return &repository{db: db}
}

// owned returns the condition that the case in cases is owner's, and its arguments: the
// OU handle, then each role, in placeholders numbered from first. Its text holds only
// placeholders, so a query may join it in; every value is bound.
func owned(first int, owner Owner) (string, []any) {
	args := make([]any, 0, 1+len(owner.Roles))
	args = append(args, owner.OUHandle)
	roles := make([]string, len(owner.Roles))
	for i, role := range owner.Roles {
		roles[i] = fmt.Sprintf("$%d", first+1+i)
		args = append(args, role)
	}
	return fmt.Sprintf(`EXISTS (
	SELECT 1 FROM case_parties
	WHERE case_parties.case_id = cases.id AND case_parties.party_type = 'ou'
	AND case_parties.party_id = $%d AND case_parties.role IN (%s)
)`, first, strings.Join(roles, ",")), args
}

// filtered returns cond with filter's conditions ANDed on, and args with their values
// appended, numbering the new placeholders after args. Its text holds only placeholders and
// attribute keys that match attributeKeyPattern, so a query may join it in; every value is
// bound. Attribute conditions follow in key order, so a filter always gives the same query.
func filtered(cond string, args []any, filter ListFilter) (string, []any, error) {
	if filter.Query != "" {
		args = append(args, "%"+escapeLike(strings.ToLower(filter.Query))+"%")
		n := len(args)
		cond += fmt.Sprintf(` AND (LOWER(cases.id) LIKE $%d ESCAPE '\' OR LOWER(cases.name) LIKE $%d ESCAPE '\')`, n, n)
	}
	if filter.State != "" {
		args = append(args, filter.State)
		cond += fmt.Sprintf(` AND cases.state = $%d`, len(args))
	}
	for _, key := range slices.Sorted(maps.Keys(filter.Attributes)) {
		if !attributeKeyPattern.MatchString(key) {
			return "", nil, fmt.Errorf("attribute filter %q: not a valid key", key)
		}
		args = append(args, filter.Attributes[key])
		cond += fmt.Sprintf(` AND cases.attributes->>'%s' = $%d`, key, len(args))
	}
	return cond, args, nil
}

// likeEscaper escapes LIKE's escape character and wildcards, so they match as themselves.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLike(s string) string {
	return likeEscaper.Replace(s)
}

func (r *repository) ListCases(ctx context.Context, owner Owner, filter ListFilter, offset, limit int) ([]Case, int64, error) {
	if owner.OUHandle == "" || len(owner.Roles) == 0 {
		return []Case{}, 0, nil
	}
	cond, args := owned(1, owner)
	cond, args, err := filtered(cond, args, filter)
	if err != nil {
		return nil, 0, err
	}
	var total int64
	countQuery := `SELECT count(*) FROM cases WHERE ` + cond // #nosec G202 -- owned's and filtered's texts hold only numbered placeholders and checked attribute keys; every value is bound.
	if err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page := fmt.Sprintf("OFFSET $%d LIMIT $%d", len(args)+1, len(args)+2)
	// #nosec G202 -- caseColumns is a constant, and owned's, filtered's and page's texts hold only numbered placeholders and checked attribute keys; every value is bound.
	q := `
		SELECT ` + caseColumns + `
		FROM cases
		WHERE ` + cond + `
		ORDER BY created_at DESC
		` + page + `
	`
	rows, err := r.db.QueryContext(ctx, q, append(args, offset, limit)...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	cases := []Case{}
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, 0, err
		}
		cases = append(cases, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return cases, total, nil
}

func (r *repository) GetCase(ctx context.Context, owner Owner, id string) (*Case, error) {
	if owner.OUHandle == "" || len(owner.Roles) == 0 {
		return nil, ErrCaseNotFound
	}
	cond, args := owned(2, owner)
	q := `SELECT ` + caseColumns + ` FROM cases WHERE id = $1 AND ` + cond // #nosec G202 -- caseColumns is a constant and owned's text holds only numbered placeholders; every value is bound.
	c, err := scanCase(r.db.QueryRowContext(ctx, q, append([]any{id}, args...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCaseNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}
