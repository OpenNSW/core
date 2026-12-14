// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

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
		StorageRead:            "storage:read",
		StorageWrite:           "storage:write",
		StorageInternalWrite:   "storage:internalwrite",
		PaymentWebhookProcess:  "payment-webhooks:process",
		PaymentWebhookValidate: "payment-webhooks:validate",
	}
}
