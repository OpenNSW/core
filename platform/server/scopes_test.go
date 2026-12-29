// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"strings"
	"testing"
)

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
		"CompanyWrite":           sc.CompanyWrite,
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
	if err := sc.Validate(); err != nil {
		t.Fatalf("DefaultScopes().Validate() = %v, want nil", err)
	}
}

func TestScopes_Validate(t *testing.T) {
	if err := (Scopes{}).Validate(); err == nil || !strings.Contains(err.Error(), "TaskRead") {
		t.Fatalf("empty Scopes.Validate() = %v, want TaskRead error", err)
	}

	sc := DefaultScopes()
	sc.StorageInternalWrite = "   "
	if err := sc.Validate(); err == nil || !strings.Contains(err.Error(), "StorageInternalWrite") {
		t.Fatalf("blank StorageInternalWrite Validate() = %v, want StorageInternalWrite error", err)
	}

	sc = DefaultScopes()
	sc.CompanyWrite = ""
	if err := sc.Validate(); err == nil || !strings.Contains(err.Error(), "CompanyWrite") {
		t.Fatalf("empty CompanyWrite Validate() = %v, want CompanyWrite error", err)
	}
}
