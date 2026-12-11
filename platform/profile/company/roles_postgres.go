// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

// rolesScanner reads a text[] column into the Roles it points to. NULL reads as no roles.
type rolesScanner struct{ roles *Roles }

// Scan reads a text[] value.
func (r rolesScanner) Scan(src any) error {
	var roles []string
	if err := pgtype.NewMap().SQLScanner(&roles).Scan(src); err != nil {
		return fmt.Errorf("company: reading roles: %w", err)
	}
	if roles == nil {
		roles = []string{}
	}
	*r.roles = roles
	return nil
}

// rolesValue writes roles as a text[] literal; nil writes an empty array.
func rolesValue(roles []string) (string, error) {
	if roles == nil {
		roles = []string{}
	}
	b, err := pgtype.NewMap().Encode(pgtype.TextArrayOID, pgtype.TextFormatCode, roles, nil)
	if err != nil {
		return "", fmt.Errorf("company: writing roles: %w", err)
	}
	return string(b), nil
}
