// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRolesScanner(t *testing.T) {
	tests := []struct {
		name string
		src  any
		want Roles
	}{
		{name: "one role", src: "{role-a}", want: Roles{"role-a"}},
		{name: "several roles", src: []byte("{role-a,role-b}"), want: Roles{"role-a", "role-b"}},
		{name: "quoted role", src: `{"has space","q\"x"}`, want: Roles{"has space", `q"x`}},
		{name: "empty array", src: "{}", want: Roles{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got Roles
			require.NoError(t, rolesScanner{&got}.Scan(tt.src))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRolesScanner_RefusesNonArray(t *testing.T) {
	var got Roles
	err := rolesScanner{&got}.Scan("not an array")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "company: reading roles")
}

func TestRolesScanner_NullIsEmpty(t *testing.T) {
	got := Roles{"stale"}
	require.NoError(t, rolesScanner{&got}.Scan(nil))
	assert.Equal(t, Roles{}, got)
}

func TestRolesValue(t *testing.T) {
	tests := []struct {
		name  string
		roles []string
		want  string
	}{
		{name: "nil is an empty array", roles: nil, want: "{}"},
		{name: "empty", roles: []string{}, want: "{}"},
		{name: "several roles", roles: []string{"role-a", "role-b"}, want: "{role-a,role-b}"},
		{name: "quoted role", roles: []string{"has space"}, want: `{"has space"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rolesValue(tt.roles)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRolesValue_ScanRoundTrip(t *testing.T) {
	in := []string{"role-a", "has space", `q"x`, `back\slash`, "{brace}"}
	v, err := rolesValue(in)
	require.NoError(t, err)
	var out Roles
	require.NoError(t, rolesScanner{&out}.Scan(v))
	assert.Equal(t, Roles(in), out)
}
