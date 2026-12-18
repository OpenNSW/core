// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package user

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// postgresStore is the PostgreSQL store on the user_records table. The deployment creates
// that table; this store only reads and writes it.
type postgresStore struct {
	db *sql.DB
}

var _ store = (*postgresStore)(nil)

// Get returns the user with id, or ErrUserNotFound. A NULL phone_number reads as "", and
// a NULL created_at or updated_at as the zero time.
func (s *postgresStore) Get(ctx context.Context, id string) (*Record, error) {
	var (
		record               Record
		phone                sql.NullString
		data                 []byte
		createdAt, updatedAt sql.NullTime
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, idp_user_id, email, phone_number, ou_id, ou_handle, data, created_at, updated_at
		FROM user_records WHERE id = $1`, id,
	).Scan(&record.ID, &record.IDPUserID, &record.Email, &phone, &record.OUID, &record.OUHandle, &data, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, fmt.Errorf("database query failed: %w", err)
	}
	record.PhoneNumber = phone.String
	record.Data = data
	record.CreatedAt = createdAt.Time
	record.UpdatedAt = updatedAt.Time
	return &record, nil
}

// FindByIDPUserID returns the ID and identity of the user the identity provider knows as
// idpUserID, and false when there is none. A NULL phone_number reads as "".
func (s *postgresStore) FindByIDPUserID(ctx context.Context, idpUserID string) (*Record, bool, error) {
	record := Record{IDPUserID: idpUserID}
	var phone sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT id, email, phone_number, ou_id, ou_handle FROM user_records WHERE idp_user_id = $1`, idpUserID,
	).Scan(&record.ID, &record.Email, &phone, &record.OUID, &record.OUHandle)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("database query failed: %w", err)
	}
	record.PhoneNumber = phone.String
	return &record, true, nil
}

// InsertIfAbsent adds record unless a user with its IDPUserID exists, and reports whether it
// added it.
func (s *postgresStore) InsertIfAbsent(ctx context.Context, record *Record) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO user_records (id, idp_user_id, email, phone_number, ou_id, ou_handle, data, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now())
		ON CONFLICT (idp_user_id) DO NOTHING`,
		record.ID, record.IDPUserID, record.Email, record.PhoneNumber, record.OUID, record.OUHandle, []byte(record.Data))
	if err != nil {
		return false, fmt.Errorf("database insert failed: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("database insert failed: %w", err)
	}
	return inserted > 0, nil
}

// UpdateIdentity sets the email, phone_number, ou_id and ou_handle of the user with id, and
// its updated_at, or returns ErrUserNotFound.
func (s *postgresStore) UpdateIdentity(ctx context.Context, id, email, phone, ouID, ouHandle string) error {
	return s.updateUser(ctx,
		`UPDATE user_records SET email = $1, phone_number = $2, ou_id = $3, ou_handle = $4, updated_at = now()
		WHERE id = $5`, email, phone, ouID, ouHandle, id)
}

// UpdateData replaces the data of the user with id and sets its updated_at, or returns
// ErrUserNotFound.
func (s *postgresStore) UpdateData(ctx context.Context, id string, data []byte) error {
	return s.updateUser(ctx, `UPDATE user_records SET data = $1, updated_at = now() WHERE id = $2`, data, id)
}

// updateUser runs statement, an UPDATE of one user's row by its id, and returns
// ErrUserNotFound when it changed no row.
func (s *postgresStore) updateUser(ctx context.Context, statement string, args ...any) error {
	result, err := s.db.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("database update failed: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("database update failed: %w", err)
	}
	if updated == 0 {
		return ErrUserNotFound
	}
	return nil
}

// Ping checks that the database can be reached.
func (s *postgresStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}
