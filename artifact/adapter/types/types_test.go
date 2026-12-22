// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package types

import (
	"strings"
	"testing"
)

func TestExecutionPhase_Scope(t *testing.T) {
	want := map[ExecutionPhase]PhaseScope{
		PhasePreResume:     ScopeStep,
		PhasePostResume:    ScopeStep,
		PhaseTaskStarted:   ScopeTask,
		PhaseTaskCompleted: ScopeTask,
	}
	for phase, scope := range want {
		if got, ok := phase.Scope(); !ok || got != scope {
			t.Errorf("%s.Scope() = %v, %v; want %v, true", phase, got, ok, scope)
		}
	}
	if _, ok := ExecutionPhase("pre_resume").Scope(); ok {
		t.Error("a lower-case phase was reported as known")
	}
	if got := len(Phases()); got != len(want) {
		t.Errorf("Phases() lists %d phases, want %d", got, len(want))
	}
}

func TestValidateExtensions(t *testing.T) {
	cases := []struct {
		name    string
		exts    []ExtensionConfig
		scope   PhaseScope
		wantErr string // empty: valid
	}{
		{name: "none", scope: ScopeStep},
		{name: "step phases, default and explicit modes", scope: ScopeStep, exts: []ExtensionConfig{
			{ID: "authz", Phase: PhasePreResume},
			{ID: "audit", Phase: PhasePostResume, Mode: ModeSync},
		}},
		{name: "task phases", scope: ScopeTask, exts: []ExtensionConfig{
			{ID: "audit", Phase: PhaseTaskStarted, Mode: ModeAsync},
			{ID: "notify", Phase: PhaseTaskCompleted},
		}},
		{name: "unknown phase", scope: ScopeStep, wantErr: `unknown phase "PRE_RESUM"`,
			exts: []ExtensionConfig{{ID: "authz", Phase: "PRE_RESUM"}}},
		{name: "task phase on a step", scope: ScopeStep, wantErr: "belongs on a task template, not a step template",
			exts: []ExtensionConfig{{ID: "audit", Phase: PhaseTaskStarted}}},
		{name: "step phase on a task", scope: ScopeTask, wantErr: "belongs on a step template, not a task template",
			exts: []ExtensionConfig{{ID: "authz", Phase: PhasePreResume}}},
		{name: "unknown mode", scope: ScopeTask, wantErr: `unknown mode "async"`,
			exts: []ExtensionConfig{{ID: "audit", Phase: PhaseTaskStarted, Mode: "async"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateExtensions(c.exts, c.scope)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, c.wantErr)
			}
		})
	}
}
