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

	// GetOrCreateUser creates or retrieves a user record by idpUserID.
	// Returns the user ID of the created or existing record, or an error on failure.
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
func (s *service) GetOrCreateUser(ctx context.Context, idpUserID, email, phone, ouID, ouHandle string) (string, error) {
	if idpUserID == "" {
		return "", ErrInvalidUserID
	}

	existingID, found, err := s.userIDByIDP(ctx, idpUserID)
	if err != nil {
		return "", err
	}
	if found {
		return existingID, nil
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
		duplicateID, found, lookupErr := s.userIDByIDP(ctx, idpUserID)
		if lookupErr != nil {
			return "", lookupErr
		}
		if found {
			slog.Debug("user record already exists after insert", "idp_user_id", idpUserID, "user_id", duplicateID)
			return duplicateID, nil
		}
		return "", fmt.Errorf("user record insert skipped but existing record not found")
	}

	slog.Debug("user record created", "id", record.ID, "email", email)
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

// userIDByIDP returns the ID of the user with idpUserID, and false when there is none.
func (s *service) userIDByIDP(ctx context.Context, idpUserID string) (string, bool, error) {
	id, found, err := s.store.FindIDByIDPUserID(ctx, idpUserID)
	if err != nil {
		slog.Error("failed to fetch user record", "idp_user_id", idpUserID, "error", err)
		return "", false, err
	}
	if !found {
		slog.Debug("user record not found", "idp_user_id", idpUserID)
	}
	return id, found, nil
}

// Health checks if the service can access the store.
func (s *service) Health(ctx context.Context) error {
	if err := s.store.Ping(ctx); err != nil {
		slog.Error("user service health check failed", "error", err)
		return fmt.Errorf("user service health check failed: %w", err)
	}
	return nil
}
