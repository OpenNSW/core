// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// postgresStore is the PostgreSQL store on the company_records table. The deployment creates
// that table; this store only reads and writes it.
type postgresStore struct {
	db *sql.DB
}

var _ store = (*postgresStore)(nil)

// recordColumns are the company_records columns scanRecord reads, in its order.
const recordColumns = `id, name, ou_handle, roles, data, created_at, updated_at`

const (
	selectByID       = `SELECT ` + recordColumns + ` FROM company_records WHERE id = $1`
	selectByOUHandle = `SELECT ` + recordColumns + ` FROM company_records WHERE ou_handle = $1`
)

// uniqueViolation is the Postgres SQLSTATE for a unique constraint violation.
const uniqueViolation = "23505"

// isUniqueViolation reports whether err is a Postgres unique constraint violation.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolation
}

// scanRecord reads one row of recordColumns. A NULL created_at or updated_at reads as the zero
// time.
func scanRecord(row interface{ Scan(dest ...any) error }) (*Record, error) {
	var (
		record               Record
		data                 []byte
		createdAt, updatedAt sql.NullTime
	)
	if err := row.Scan(&record.ID, &record.Name, &record.OUHandle, rolesScanner{&record.Roles}, &data, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	record.Data = data
	record.CreatedAt = createdAt.Time
	record.UpdatedAt = updatedAt.Time
	return &record, nil
}

// Get returns the company with id, or ErrCompanyNotFound.
func (s *postgresStore) Get(ctx context.Context, id string) (*Record, error) {
	return s.getOne(ctx, selectByID, id)
}

// GetByOUHandle returns the company with ouHandle, or ErrCompanyNotFound.
func (s *postgresStore) GetByOUHandle(ctx context.Context, ouHandle string) (*Record, error) {
	return s.getOne(ctx, selectByOUHandle, ouHandle)
}

// getOne runs query, one of the select statements, with value and reads the company it finds.
func (s *postgresStore) getOne(ctx context.Context, query, value string) (*Record, error) {
	record, err := scanRecord(s.db.QueryRowContext(ctx, query, value))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCompanyNotFound
		}
		return nil, fmt.Errorf("database query failed: %w", err)
	}
	return record, nil
}

// List returns the page of companies query asks for, ordered by name, and how many companies
// match in all. When the page is the first and not full, its length is the count, and the
// count query is skipped.
func (s *postgresStore) List(ctx context.Context, query listQuery) ([]Summary, int64, error) {
	var (
		conds []string
		args  []any
	)
	if query.Role != "" {
		args = append(args, query.Role)
		conds = append(conds, fmt.Sprintf("roles @> ARRAY[$%d]::text[]", len(args)))
	}
	if query.Name != "" {
		args = append(args, "%"+query.Name+"%")
		conds = append(conds, fmt.Sprintf("name ILIKE $%d", len(args)))
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}

	// #nosec G202 -- where and the page clause hold only numbered placeholders; every value is bound.
	listQuery := `SELECT id, name, roles FROM company_records` + where +
		fmt.Sprintf(` ORDER BY name ASC OFFSET $%d LIMIT $%d`, len(args)+1, len(args)+2)
	items, err := s.listSummaries(ctx, listQuery, append(slices.Clone(args), query.Offset, query.Limit)...)
	if err != nil {
		return nil, 0, fmt.Errorf("database query failed: %w", err)
	}

	if len(items) < query.Limit && query.Offset == 0 {
		return items, int64(len(items)), nil
	}
	var total int64
	countQuery := `SELECT count(*) FROM company_records` + where // #nosec G202 -- where holds only numbered placeholders; every value is bound.
	if err := s.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("database query failed: %w", err)
	}
	return items, total, nil
}

// listSummaries runs query and reads each row's id, name and roles. An empty result is an
// empty, non-nil slice.
func (s *postgresStore) listSummaries(ctx context.Context, query string, args ...any) ([]Summary, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []Summary{}
	for rows.Next() {
		var item Summary
		if err := rows.Scan(&item.ID, &item.Name, rolesScanner{&item.Roles}); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// MergeData adds data's keys to the company's data with the jsonb || operator, in one
// statement, so concurrent merges don't overwrite each other.
func (s *postgresStore) MergeData(ctx context.Context, id string, data []byte) error {
	return s.exec(ctx, "failed to update company data",
		`UPDATE company_records SET data = data || $1::jsonb, updated_at = now() WHERE id = $2`, string(data), id)
}

// ReplaceData replaces the company's data, or returns ErrCompanyNotFound.
func (s *postgresStore) ReplaceData(ctx context.Context, id string, data []byte) error {
	return s.exec(ctx, "failed to replace company data",
		`UPDATE company_records SET data = $1::jsonb, updated_at = now() WHERE id = $2`, string(data), id)
}

// UpdateFields sets the fields that are non-nil, or returns ErrCompanyNotFound, or
// ErrOUHandleConflict when another company has the OU handle.
func (s *postgresStore) UpdateFields(ctx context.Context, id string, fields CompanyFieldsUpdate) error {
	var (
		sets []string
		args []any
	)
	set := func(column string, value any) {
		args = append(args, value)
		sets = append(sets, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if fields.Name != nil {
		set("name", *fields.Name)
	}
	if fields.OUHandle != nil {
		set("ou_handle", *fields.OUHandle)
	}
	if fields.Roles != nil {
		roles, err := rolesValue(*fields.Roles)
		if err != nil {
			return err
		}
		set("roles", roles)
	}
	if fields.Data != nil {
		args = append(args, string(fields.Data))
		sets = append(sets, fmt.Sprintf("data = $%d::jsonb", len(args)))
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, id)
	// #nosec G202 -- sets hold only constant column names and numbered placeholders; every value is bound.
	query := `UPDATE company_records SET ` + strings.Join(sets, ", ") +
		fmt.Sprintf(`, updated_at = now() WHERE id = $%d`, len(args))
	return s.exec(ctx, "failed to update company fields", query, args...)
}

// exec runs an UPDATE of one company. It returns ErrCompanyNotFound when the update
// changed no row, ErrOUHandleConflict on a unique violation, and other errors wrapped
// with msg.
func (s *postgresStore) exec(ctx context.Context, msg, query string, args ...any) error {
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrOUHandleConflict
		}
		return fmt.Errorf("%s: %w", msg, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", msg, err)
	}
	if n == 0 {
		return ErrCompanyNotFound
	}
	return nil
}

// insertCompany is the INSERT that Insert and Upsert share.
const insertCompany = `INSERT INTO company_records (id, name, ou_handle, roles, data, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5::jsonb, now(), now())`

// upsertCompany updates every column but id and created_at when the id exists.
const upsertCompany = insertCompany + `
ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, ou_handle = EXCLUDED.ou_handle,
	roles = EXCLUDED.roles, data = EXCLUDED.data, updated_at = EXCLUDED.updated_at`

// returningTimes reads back the row's timestamps into the record written.
const returningTimes = `
RETURNING created_at, updated_at`

// Insert adds record and sets its timestamps from the row. It returns ErrCompanyConflict when
// another company has the ID or OU handle.
func (s *postgresStore) Insert(ctx context.Context, record *Record) error {
	if err := s.write(ctx, insertCompany+returningTimes, record); err != nil {
		if isUniqueViolation(err) {
			return ErrCompanyConflict
		}
		return fmt.Errorf("database insert failed: %w", err)
	}
	return nil
}

// Upsert adds record, or replaces every column but id and created_at when its id exists, as
// one INSERT ... ON CONFLICT statement, and sets its timestamps from the row. It returns
// ErrOUHandleConflict when another company has the OU handle.
func (s *postgresStore) Upsert(ctx context.Context, record *Record) error {
	if err := s.write(ctx, upsertCompany+returningTimes, record); err != nil {
		if isUniqueViolation(err) {
			return ErrOUHandleConflict
		}
		return fmt.Errorf("failed to upsert company record: %w", err)
	}
	return nil
}

// write runs query, an insert or upsert of record, and fills record's timestamps from the row.
func (s *postgresStore) write(ctx context.Context, query string, record *Record) error {
	roles, err := rolesValue(record.Roles)
	if err != nil {
		return err
	}
	var createdAt, updatedAt sql.NullTime
	err = s.db.QueryRowContext(ctx, query,
		record.ID, record.Name, record.OUHandle, roles, string(record.Data),
	).Scan(&createdAt, &updatedAt)
	if err != nil {
		return err
	}
	record.CreatedAt = createdAt.Time
	record.UpdatedAt = updatedAt.Time
	return nil
}

// Ping checks that the database can be reached.
func (s *postgresStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}
