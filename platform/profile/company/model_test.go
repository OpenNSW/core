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

	b, err = json.Marshal(Summary{ID: "co-1", Name: "ACME", Roles: Roles{"cha"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"co-1","name":"ACME","roles":["cha"]}`, string(b))
}

func TestRecord_HasRole(t *testing.T) {
	r := &Record{Roles: Roles{"forwarder", "cha"}}
	assert.True(t, r.HasRole("cha"))
	assert.False(t, r.HasRole("CHA"))
	assert.False(t, (&Record{}).HasRole("cha"))
}

func TestNormalizeRoles(t *testing.T) {
	got, err := normalizeRoles([]string{" cha", "forwarder ", "cha"})
	require.NoError(t, err)
	assert.Equal(t, Roles{"cha", "forwarder"}, got)

	got, err = normalizeRoles(nil)
	require.NoError(t, err)
	assert.Equal(t, Roles{}, got)

	for _, blank := range []string{"", "  "} {
		_, err = normalizeRoles([]string{"cha", blank})
		assert.True(t, errors.Is(err, ErrBlankRole), "role %q: %v", blank, err)
	}
}
