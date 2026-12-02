// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package authz

import (
	"testing"

	"github.com/OpenNSW/core/platform/taskauthz"
	"github.com/OpenNSW/core/taskflow/extensions"
)

func TestRegister(t *testing.T) {
	tests := []struct {
		name    string
		nilReg  bool
		catalog taskauthz.Catalog
		wantErr bool
	}{
		{name: "nil registry", nilReg: true, catalog: testCatalog(), wantErr: true},
		{name: "empty catalog", catalog: taskauthz.Catalog{}, wantErr: true},
		{name: "roles only", catalog: taskauthz.Catalog{Roles: map[string]string{"applicant": "Applicant"}}, wantErr: false},
		{name: "clients only", catalog: taskauthz.Catalog{Clients: map[string]string{"reviewer": "REVIEWER_CLIENT"}}, wantErr: false},
		{name: "valid full", catalog: testCatalog(), wantErr: false},
		// The system principal is reserved: a catalog that maps it would let a
		// request satisfy a rule meant for in-process callers only.
		{name: "system as a role", catalog: taskauthz.Catalog{Roles: map[string]string{"applicant": "Applicant", taskauthz.SystemPrincipal: "Applicant"}}, wantErr: true},
		{name: "system as a client", catalog: taskauthz.Catalog{Clients: map[string]string{taskauthz.SystemPrincipal: "REVIEWER_CLIENT"}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var reg *extensions.Registry
			if !tc.nilReg {
				reg = extensions.NewRegistry()
			}
			if err := Register(reg, tc.catalog); (err != nil) != tc.wantErr {
				t.Fatalf("Register() err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestRegister_Duplicate(t *testing.T) {
	reg := extensions.NewRegistry()
	if err := Register(reg, testCatalog()); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	if err := Register(reg, testCatalog()); err == nil {
		t.Fatalf("second Register of %q: want error, got nil", ExtAuthz)
	}
}
