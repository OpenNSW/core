// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package user

import (
	"errors"
)

// ErrUserNotFound is returned when there is no user record with the ID asked for.
var ErrUserNotFound = errors.New("user not found")

// ErrInvalidUserID is returned when an invalid user ID is provided.
var ErrInvalidUserID = errors.New("invalid user ID")
