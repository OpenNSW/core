// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import "errors"

var ErrCompanyNotFound = errors.New("company not found")

var ErrInvalidCompanyID = errors.New("invalid company ID")

// ErrCompanyConflict is returned when a new company's ID or OUHandle is one another company
// already has.
var ErrCompanyConflict = errors.New("company with this id or ou_handle already exists")

// ErrInvalidCompanyData is returned when a company to write has no name, a field longer than its
// column holds or holding a NUL character or invalid UTF-8, or data that is not a JSON object.
var ErrInvalidCompanyData = errors.New("invalid company data")

// ErrOUHandleConflict is returned when a company's OUHandle would be one another company
// already has.
var ErrOUHandleConflict = errors.New("ou_handle already in use by another company")

// ErrBlankRole is returned when a company role to write is empty or only spaces.
var ErrBlankRole = errors.New("company role cannot be empty")
