// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoles_MarshalJSON(t *testing.T) {
	b, err := json.Marshal(Summary{ID: "co-1", Name: "ACME"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"co-1","name":"ACME","roles":[]}`, string(b))

	b, err = json.Marshal(Summary{ID: "co-1", Name: "ACME", Roles: Roles{"role-a"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"co-1","name":"ACME","roles":["role-a"]}`, string(b))
}

func TestRecord_HasRole(t *testing.T) {
	r := &Record{Roles: Roles{"role-b", "role-a"}}
	assert.True(t, r.HasRole("role-a"))
	assert.False(t, r.HasRole("ROLE-A"))
	assert.False(t, (&Record{}).HasRole("role-a"))
}

func TestNormalizeRoles(t *testing.T) {
	got, err := normalizeRoles([]string{" role-a", "role-b ", "role-a"})
	require.NoError(t, err)
	assert.Equal(t, Roles{"role-a", "role-b"}, got)

	got, err = normalizeRoles(nil)
	require.NoError(t, err)
	assert.Equal(t, Roles{}, got)

	for _, blank := range []string{"", "  "} {
		_, err = normalizeRoles([]string{"role-a", blank})
		assert.True(t, errors.Is(err, ErrBlankRole), "role %q: %v", blank, err)
	}
}
