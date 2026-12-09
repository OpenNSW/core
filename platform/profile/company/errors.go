// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import "errors"

var ErrCompanyNotFound = errors.New("company not found")

var ErrInvalidCompanyID = errors.New("invalid company ID")

// ErrOUHandleConflict is returned when a company's OUHandle would be one another company
// already has.
var ErrOUHandleConflict = errors.New("ou_handle already in use by another company")

// ErrBlankRole is returned when a company role to write is empty or only spaces.
var ErrBlankRole = errors.New("company role cannot be empty")
