// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import "context"

// store reads and writes company records. It applies no rules: the service validates input,
// fills a new company's defaults, cleans up roles and resolves paging.
type store interface {
	// Get returns the company with id, or ErrCompanyNotFound.
	Get(ctx context.Context, id string) (*Record, error)

	// GetByOUHandle returns the company with ouHandle, or ErrCompanyNotFound.
	GetByOUHandle(ctx context.Context, ouHandle string) (*Record, error)

	// List returns the page of companies query asks for, ordered by name, and how many
	// companies match in all. It returns an empty, non-nil slice when none do.
	List(ctx context.Context, query listQuery) ([]Summary, int64, error)

	// MergeData adds data's keys to the company's data in one step, replacing the keys it
	// already has, and sets its UpdatedAt. It returns ErrCompanyNotFound when there is no
	// company with id.
	MergeData(ctx context.Context, id string, data []byte) error

	// ReplaceData replaces the company's data with data and sets its UpdatedAt. It returns
	// ErrCompanyNotFound when there is no company with id.
	ReplaceData(ctx context.Context, id string, data []byte) error

	// UpdateFields sets the fields that are non-nil and the company's UpdatedAt, in one
	// statement. It returns
	// ErrCompanyNotFound when there is no company with id, and ErrOUHandleConflict when another
	// company has the OU handle.
	UpdateFields(ctx context.Context, id string, fields CompanyFieldsUpdate) error

	// Insert adds record and sets its CreatedAt and UpdatedAt from the record stored. It
	// returns ErrCompanyConflict when another company has its ID or OU handle.
	Insert(ctx context.Context, record *Record) error

	// Upsert adds record, or replaces every field but its ID and CreatedAt when a company
	// with its ID exists, in one atomic step that concurrent callers can run safely. It sets
	// record's CreatedAt and UpdatedAt from the record stored, and returns
	// ErrOUHandleConflict when another company has the OU handle.
	Upsert(ctx context.Context, record *Record) error

	// Ping checks that the store can be reached.
	Ping(ctx context.Context) error
}

// listQuery is a page of companies to list. An empty Role or Name matches every company.
type listQuery struct {
	// Role matches companies that hold it.
	Role string
	// Name matches companies whose name contains it, ignoring case.
	Name   string
	Offset int
	Limit  int
}
