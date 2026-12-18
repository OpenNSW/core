// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package user

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
)

// Service defines operations for user profile management.
type Service interface {
	// GetUser retrieves a user record by the user ID.
	// Returns ErrUserNotFound if no record exists, or an error on failure.
	GetUser(ctx context.Context, id string) (*Record, error)

	// GetOrCreateUser returns the ID of the user record for idpUserID, creating the record
	// when there is none. An existing record takes the given email, phone, OU ID and OU
	// handle when any of them differs from its own.
	// If err is non-nil, the returned user ID will be empty.
	GetOrCreateUser(ctx context.Context, idpUserID, email, phone, ouID, ouHandle string) (string, error)

	// UpdateUserData updates the Data field for an existing user record.
	// The provided data should be valid JSON bytes.
	// Returns ErrUserNotFound if the user does not exist.
	UpdateUserData(ctx context.Context, id string, data []byte) error

	// Health checks if the service can reach its store.
	Health(ctx context.Context) error
}

// service implements the Service interface on a store.
type service struct {
	store store
}

// NewService creates a user service on db, a PostgreSQL database with the user_records table.
func NewService(db *sql.DB) Service {
	return newService(&postgresStore{db: db})
}

func newService(s store) Service {
	return &service{store: s}
}

// GetUser retrieves a user record.
func (s *service) GetUser(ctx context.Context, id string) (*Record, error) {
	if id == "" {
		return nil, ErrInvalidUserID
	}
	record, err := s.store.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			slog.Debug("user record not found", "id", id)
			return nil, err
		}
		slog.Error("failed to fetch user record", "id", id, "error", err)
		return nil, err
	}
	return record, nil
}

// GetOrCreateUser creates a new user record if one does not exist for idpUserID, and returns
// the user's ID either way. A new record gets a random UUID and an empty JSON object as its
// data. When another caller adds the same idpUserID between the lookup and the insert, the
// insert adds nothing and the other caller's user ID is returned.
//
// An existing record, the other caller's included, follows the identity provider: when the
// given email, phone, OU ID or OU handle differs from the stored one, the record takes all
// four given values. A failed update is logged, and the record's ID is still returned.
func (s *service) GetOrCreateUser(ctx context.Context, idpUserID, email, phone, ouID, ouHandle string) (string, error) {
	if idpUserID == "" {
		return "", ErrInvalidUserID
	}

	existing, found, err := s.userByIDP(ctx, idpUserID)
	if err != nil {
		return "", err
	}
	if found {
		s.refreshIdentity(ctx, existing, email, phone, ouID, ouHandle)
		return existing.ID, nil
	}

	record := &Record{
		ID:          uuid.New().String(),
		IDPUserID:   idpUserID,
		Email:       email,
		PhoneNumber: phone,
		OUID:        ouID,
		OUHandle:    ouHandle,
		Data:        []byte(`{}`),
	}
	inserted, err := s.store.InsertIfAbsent(ctx, record)
	if err != nil {
		slog.Error("failed to create user record", "id", record.ID, "error", err)
		return "", err
	}
	if !inserted {
		duplicate, found, lookupErr := s.userByIDP(ctx, idpUserID)
		if lookupErr != nil {
			return "", lookupErr
		}
		if found {
			slog.Debug("user record already exists after insert", "idp_user_id", idpUserID, "user_id", duplicate.ID)
			s.refreshIdentity(ctx, duplicate, email, phone, ouID, ouHandle)
			return duplicate.ID, nil
		}
		return "", fmt.Errorf("user record insert skipped but existing record not found")
	}

	slog.Debug("user record created", "id", record.ID)
	return record.ID, nil
}

// UpdateUserData updates the Data field for a user record.
func (s *service) UpdateUserData(ctx context.Context, userID string, data []byte) error {
	if userID == "" {
		return ErrInvalidUserID
	}
	if err := s.store.UpdateData(ctx, userID, data); err != nil {
		if errors.Is(err, ErrUserNotFound) {
			slog.Debug("user record not found for update", "id", userID)
			return err
		}
		slog.Error("failed to update user data", "id", userID, "error", err)
		return err
	}
	slog.Debug("user data updated", "id", userID)
	return nil
}

// userByIDP returns the ID and identity of the user with idpUserID, and false when there is
// none.
func (s *service) userByIDP(ctx context.Context, idpUserID string) (*Record, bool, error) {
	record, found, err := s.store.FindByIDPUserID(ctx, idpUserID)
	if err != nil {
		slog.Error("failed to fetch user record", "idp_user_id", idpUserID, "error", err)
		return nil, false, err
	}
	if !found {
		slog.Debug("user record not found", "idp_user_id", idpUserID)
	}
	return record, found, nil
}

// refreshIdentity gives stored, an existing user's record, the given email, phone, OU ID and
// OU handle when any of them differs from its own. It logs the names of the fields that
// differ and the OU handles, never an email or phone value. A failed update is logged and
// changes nothing.
func (s *service) refreshIdentity(ctx context.Context, stored *Record, email, phone, ouID, ouHandle string) {
	changed := changedIdentityFields(stored, email, phone, ouID, ouHandle)
	if len(changed) == 0 {
		return
	}
	if err := s.store.UpdateIdentity(ctx, stored.ID, email, phone, ouID, ouHandle); err != nil {
		slog.Error("failed to update user identity", "id", stored.ID, "fields", changed, "error", err)
		return
	}
	slog.Info("user identity updated", "id", stored.ID, "fields", changed,
		"old_ou_handle", stored.OUHandle, "new_ou_handle", ouHandle)
}

// changedIdentityFields names the columns of stored's identity whose value differs from the
// given one.
func changedIdentityFields(stored *Record, email, phone, ouID, ouHandle string) []string {
	var changed []string
	for _, field := range []struct{ column, stored, given string }{
		{"email", stored.Email, email},
		{"phone_number", stored.PhoneNumber, phone},
		{"ou_id", stored.OUID, ouID},
		{"ou_handle", stored.OUHandle, ouHandle},
	} {
		if field.stored != field.given {
			changed = append(changed, field.column)
		}
	}
	return changed
}

// Health checks if the service can access the store.
func (s *service) Health(ctx context.Context) error {
	if err := s.store.Ping(ctx); err != nil {
		slog.Error("user service health check failed", "error", err)
		return fmt.Errorf("user service health check failed: %w", err)
	}
	return nil
}
