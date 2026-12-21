// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"fmt"
	"strings"
)

// Scopes names the OAuth2 scopes required by the platform's built-in routes.
// Call DefaultScopes() for neutral defaults and override any field whose name
// differs in a deployment's IdP.
type Scopes struct {
	TaskRead               string
	TaskWrite              string
	AdminRead              string
	AdminWrite             string
	CaseRead               string
	WorkflowInject         string
	ProfileRead            string
	CompanyRead            string
	CompanyAdminWrite      string
	StorageRead            string
	StorageWrite           string
	StorageInternalWrite   string
	PaymentWebhookProcess  string
	PaymentWebhookValidate string
}

// DefaultScopes returns neutral default OAuth2 scope names for all built-in
// platform routes.
func DefaultScopes() Scopes {
	return Scopes{
		TaskRead:               "task:read",
		TaskWrite:              "task:write",
		AdminRead:              "admin:read",
		AdminWrite:             "admin:write",
		CaseRead:               "case:read",
		WorkflowInject:         "workflow:inject",
		ProfileRead:            "profile:read",
		CompanyRead:            "company:read",
		CompanyAdminWrite:      "company:admin-write",
		StorageRead:            "storage:read",
		StorageWrite:           "storage:write",
		StorageInternalWrite:   "storage:internal-write",
		PaymentWebhookProcess:  "payment-webhooks:process",
		PaymentWebhookValidate: "payment-webhooks:validate",
	}
}

// Validate checks that every built-in scope name is non-empty.
func (s Scopes) Validate() error {
	fields := []struct {
		name  string
		value string
	}{
		{"TaskRead", s.TaskRead},
		{"TaskWrite", s.TaskWrite},
		{"AdminRead", s.AdminRead},
		{"AdminWrite", s.AdminWrite},
		{"CaseRead", s.CaseRead},
		{"WorkflowInject", s.WorkflowInject},
		{"ProfileRead", s.ProfileRead},
		{"CompanyRead", s.CompanyRead},
		{"CompanyAdminWrite", s.CompanyAdminWrite},
		{"StorageRead", s.StorageRead},
		{"StorageWrite", s.StorageWrite},
		{"StorageInternalWrite", s.StorageInternalWrite},
		{"PaymentWebhookProcess", s.PaymentWebhookProcess},
		{"PaymentWebhookValidate", s.PaymentWebhookValidate},
	}
	for _, f := range fields {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("scope %s must not be empty", f.name)
		}
	}
	return nil
}
