// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import "testing"

func TestDefaultScopes(t *testing.T) {
	sc := DefaultScopes()
	fields := map[string]string{
		"TaskRead":               sc.TaskRead,
		"TaskWrite":              sc.TaskWrite,
		"AdminRead":              sc.AdminRead,
		"AdminWrite":             sc.AdminWrite,
		"CaseRead":               sc.CaseRead,
		"WorkflowInject":         sc.WorkflowInject,
		"ProfileRead":            sc.ProfileRead,
		"CompanyRead":            sc.CompanyRead,
		"StorageRead":            sc.StorageRead,
		"StorageWrite":           sc.StorageWrite,
		"StorageInternalWrite":   sc.StorageInternalWrite,
		"PaymentWebhookProcess":  sc.PaymentWebhookProcess,
		"PaymentWebhookValidate": sc.PaymentWebhookValidate,
	}
	seen := make(map[string]string, len(fields))
	for name, val := range fields {
		if val == "" {
			t.Errorf("DefaultScopes().%s is empty", name)
		}
		if prev, dup := seen[val]; dup {
			t.Errorf("DefaultScopes().%s duplicates %s (%q)", name, prev, val)
		}
		seen[val] = name
	}
}
