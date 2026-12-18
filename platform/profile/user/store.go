// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package user

import "context"

// store reads and writes user records. It applies no rules: the service validates input,
// picks a new user's ID and default data, and decides what to do when a record exists.
type store interface {
	// Get returns the user with id, or ErrUserNotFound.
	Get(ctx context.Context, id string) (*Record, error)

	// FindByIDPUserID returns the user the identity provider knows as idpUserID, and false
	// when there is none. The record holds the user's ID, IDPUserID, Email, PhoneNumber,
	// OUID and OUHandle; its Data, CreatedAt and UpdatedAt are left zero.
	FindByIDPUserID(ctx context.Context, idpUserID string) (*Record, bool, error)

	// InsertIfAbsent adds record unless a user with its IDPUserID exists, and reports whether
	// it added it. The stored record gets the current time as CreatedAt and UpdatedAt.
	InsertIfAbsent(ctx context.Context, record *Record) (bool, error)

	// UpdateIdentity sets the email, phone number, OU ID and OU handle of the user with id,
	// and its UpdatedAt, or returns ErrUserNotFound.
	UpdateIdentity(ctx context.Context, id, email, phone, ouID, ouHandle string) error

	// UpdateData replaces the data of the user with id and sets its UpdatedAt, or returns
	// ErrUserNotFound.
	UpdateData(ctx context.Context, id string, data []byte) error

	// Ping checks that the store can be reached.
	Ping(ctx context.Context) error
}
