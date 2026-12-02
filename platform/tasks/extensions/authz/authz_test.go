// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package authz

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/OpenNSW/core/artifact/adapter/types"
	"github.com/OpenNSW/core/platform/taskauthz"
	"github.com/OpenNSW/core/taskflow/orchestrator"
	"github.com/OpenNSW/core/taskflow/store"
)

func testCatalog() taskauthz.Catalog {
	return taskauthz.Catalog{
		Roles:   map[string]string{"applicant": "Applicant", "agent": "Agent"},
		Clients: map[string]string{"reviewer": "REVIEWER_CLIENT"},
	}
}

func mustProps(t *testing.T, r map[string]map[string][]string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal props: %v", err)
	}
	return b
}

// ownedFn returns an taskauthz.OwnedRolesFunc yielding owned/err and counting invocations.
func ownedFn(owned map[string]bool, err error, calls *int) taskauthz.OwnedRolesFunc {
	return func(context.Context, string) (map[string]bool, error) {
		*calls++
		return owned, err
	}
}

func TestExtension_Execute(t *testing.T) {
	tests := []struct {
		name string

		props   map[string]map[string][]string
		state   string
		command string

		noInput  bool
		kind     taskauthz.PrincipalKind
		roles    []string
		clientID string
		owned    map[string]bool
		ownedErr error
		nilOwned bool // user taskauthz.Input with a nil resolver

		wantErr        error // sentinel; nil = allowed
		wantPlainError bool  // non-sentinel error expected
		wantResolves   int   // expected ownership-resolver invocations
	}{
		{
			name:    "command not allowed in state",
			props:   map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}},
			state:   "PENDING_USER",
			command: "delete",
			kind:    taskauthz.KindUser, roles: []string{"Applicant"}, owned: map[string]bool{"applicant": true},
			wantErr: ErrForbidden, wantResolves: 0,
		},
		{
			name:  "no input on context",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}},
			state: "PENDING_USER", command: "submit",
			noInput: true,
			wantErr: ErrUnauthenticated,
		},
		{
			name:  "applicant allowed: role held and owns",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}},
			state: "PENDING_USER", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Applicant"}, owned: map[string]bool{"applicant": true},
			wantErr: nil, wantResolves: 1,
		},
		{
			name:  "applicant denied: role held but not owner",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}},
			state: "PENDING_USER", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Applicant"}, owned: map[string]bool{"applicant": false},
			wantErr: ErrForbidden, wantResolves: 1,
		},
		{
			name:  "role not in allow list: denied without resolving",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"agent"}}},
			state: "PENDING_USER", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Applicant"}, owned: map[string]bool{"agent": true},
			wantErr: ErrForbidden, wantResolves: 0,
		},
		{
			name:  "agent allowed",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"agent"}}},
			state: "PENDING_USER", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Agent"}, owned: map[string]bool{"agent": true},
			wantErr: nil, wantResolves: 1,
		},
		{
			// Security case: holds Applicant+Agent, owns only as applicant, Agent-only task.
			name:  "cross-role: owns only as applicant, Agent-only task",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"agent"}}},
			state: "PENDING_USER", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Applicant", "Agent"}, owned: map[string]bool{"applicant": true, "agent": false},
			wantErr: ErrForbidden, wantResolves: 1,
		},
		{
			name:  "user with nil resolver denied",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}},
			state: "PENDING_USER", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Applicant"}, nilOwned: true,
			wantErr: ErrForbidden,
		},
		{
			name:  "resolver error is a 500-class error",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}},
			state: "PENDING_USER", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Applicant"}, ownedErr: context.DeadlineExceeded,
			wantPlainError: true, wantResolves: 1,
		},
		{
			name:  "client allowed",
			props: map[string]map[string][]string{"QUEUED_EXTERNALLY": {"approve": {"reviewer"}}},
			state: "QUEUED_EXTERNALLY", command: "approve",
			kind: taskauthz.KindClient, clientID: "REVIEWER_CLIENT",
			wantErr: nil,
		},
		{
			name:  "client denied: wrong client id",
			props: map[string]map[string][]string{"QUEUED_EXTERNALLY": {"approve": {"reviewer"}}},
			state: "QUEUED_EXTERNALLY", command: "approve",
			kind: taskauthz.KindClient, clientID: "OTHER_CLIENT",
			wantErr: ErrForbidden,
		},
		{
			name:  "system allowed: the rule names it",
			props: map[string]map[string][]string{"QUEUED_EXTERNALLY": {"submit": {taskauthz.SystemPrincipal}}},
			state: "QUEUED_EXTERNALLY", command: "submit",
			kind:    taskauthz.KindSystem,
			wantErr: nil,
		},
		{
			name:  "system denied: the rule names only users",
			props: map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant", "agent"}}},
			state: "PENDING_USER", command: "submit",
			kind:    taskauthz.KindSystem,
			wantErr: ErrForbidden,
		},
		{
			name:  "system denied: the rule names only a client",
			props: map[string]map[string][]string{"QUEUED_EXTERNALLY": {"approve": {"reviewer"}}},
			state: "QUEUED_EXTERNALLY", command: "approve",
			kind:    taskauthz.KindSystem,
			wantErr: ErrForbidden,
		},
		{
			// Security case: a system-only step (a payment, a webhook wait) must
			// refuse a user however many roles they hold and own.
			name:  "user denied on a system-only rule",
			props: map[string]map[string][]string{"PENDING_PAYMENT": {"submit": {taskauthz.SystemPrincipal}}},
			state: "PENDING_PAYMENT", command: "submit",
			kind: taskauthz.KindUser, roles: []string{"Applicant", "Agent"}, owned: map[string]bool{"applicant": true, "agent": true},
			wantErr: ErrForbidden, wantResolves: 0,
		},
		{
			name:  "client denied on a system-only rule",
			props: map[string]map[string][]string{"QUEUED_EXTERNALLY": {"submit": {taskauthz.SystemPrincipal}}},
			state: "QUEUED_EXTERNALLY", command: "submit",
			kind: taskauthz.KindClient, clientID: "REVIEWER_CLIENT",
			wantErr: ErrForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolves := 0
			in := taskauthz.Input{Kind: tc.kind, Roles: tc.roles, ClientID: tc.clientID}
			if tc.kind == taskauthz.KindUser && !tc.nilOwned {
				in.OwnedRoles = ownedFn(tc.owned, tc.ownedErr, &resolves)
			}

			ctx := context.Background()
			if !tc.noInput {
				ctx = taskauthz.WithInput(ctx, in)
			}
			record := &store.TaskRecord{TaskID: "task-1", State: tc.state, CaseID: "c1"}

			err := NewExtension(testCatalog()).Execute(ctx, record, map[string]any{"__command": tc.command}, mustProps(t, tc.props))

			switch {
			case tc.wantPlainError:
				if err == nil || errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthenticated) {
					t.Fatalf("want a non-sentinel error, got %v", err)
				}
			case tc.wantErr == nil:
				if err != nil {
					t.Fatalf("want allow (nil), got %v", err)
				}
			default:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("want errors.Is(_, %v), got %v", tc.wantErr, err)
				}
			}
			if resolves != tc.wantResolves {
				t.Errorf("ownership resolver called %d times, want %d", resolves, tc.wantResolves)
			}
		})
	}
}

func TestExtension_MalformedProperties(t *testing.T) {
	ctx := taskauthz.WithInput(context.Background(), taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Applicant"}})
	record := &store.TaskRecord{TaskID: "task-1", State: "PENDING_USER"}

	err := NewExtension(testCatalog()).Execute(ctx, record, map[string]any{"__command": "submit"}, json.RawMessage(`{not json`))
	if err == nil {
		t.Fatal("want error for malformed properties, got nil")
	}
	if errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("malformed properties should be a non-sentinel (500-class) error, got %v", err)
	}
}

func TestExtension_EmptyProperties(t *testing.T) {
	ctx := taskauthz.WithInput(context.Background(), taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Applicant"}})
	record := &store.TaskRecord{TaskID: "task-1", State: "PENDING_USER"}

	// Absent/empty rules deny (403), not 500. "null" and "{}" reach the same
	// deny-by-default path (nil/empty rule map).
	for _, props := range []json.RawMessage{nil, {}, json.RawMessage(`null`), json.RawMessage(`{}`)} {
		err := NewExtension(testCatalog()).Execute(ctx, record, map[string]any{"__command": "submit"}, props)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("properties %q: want ErrForbidden, got %v", string(props), err)
		}
	}
}

func TestExtension_MayAct(t *testing.T) {
	props := map[string]map[string][]string{
		"PENDING_USER":      {"submit": {"applicant"}, "save_draft": {"agent"}},
		"PENDING_REVIEW":    {"approve": {"reviewer"}},
		"QUEUED_EXTERNALLY": {"submit": {taskauthz.SystemPrincipal}},
		"COMPLETED":         {},
	}
	applicant := func(owned map[string]bool, err error) taskauthz.Input {
		return taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Applicant"}, OwnedRoles: ownedFn(owned, err, new(int))}
	}
	agent := taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Agent"}, OwnedRoles: ownedFn(map[string]bool{"agent": true}, nil, new(int))}
	reviewer := taskauthz.Input{Kind: taskauthz.KindClient, ClientID: "REVIEWER_CLIENT"}

	tests := []struct {
		name  string
		state string
		in    taskauthz.Input
		props json.RawMessage
		want  bool
	}{
		{"user with a role and ownership one command allows", "PENDING_USER", applicant(map[string]bool{"applicant": true}, nil), mustProps(t, props), true},
		{"another command's name in the same state", "PENDING_USER", agent, mustProps(t, props), true},
		{"user who doesn't own the case", "PENDING_USER", applicant(map[string]bool{"agent": true}, nil), mustProps(t, props), false},
		{"user with no allowed role", "PENDING_REVIEW", applicant(map[string]bool{"applicant": true}, nil), mustProps(t, props), false},
		{"user without an ownership resolver", "PENDING_USER", taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Applicant"}}, mustProps(t, props), false},
		{"client the catalog maps", "PENDING_REVIEW", reviewer, mustProps(t, props), true},
		{"client in a state it has no rule in", "PENDING_USER", reviewer, mustProps(t, props), false},
		{"another client", "PENDING_REVIEW", taskauthz.Input{Kind: taskauthz.KindClient, ClientID: "OTHER_CLIENT"}, mustProps(t, props), false},
		{"a state with no commands", "COMPLETED", applicant(map[string]bool{"applicant": true}, nil), mustProps(t, props), false},
		{"a state with no rules", "ADVANCING", applicant(map[string]bool{"applicant": true}, nil), mustProps(t, props), false},
		{"no rules at all", "PENDING_USER", applicant(map[string]bool{"applicant": true}, nil), nil, false},
		{"no principal kind", "PENDING_USER", taskauthz.Input{}, mustProps(t, props), false},
		// A reader may act on a system-only step only if they are the system, which
		// no reader is: they get read-only file references there.
		{"user on a system-only step", "QUEUED_EXTERNALLY", applicant(map[string]bool{"applicant": true}, nil), mustProps(t, props), false},
		{"client on a system-only step", "QUEUED_EXTERNALLY", reviewer, mustProps(t, props), false},
		{"system on a system-only step", "QUEUED_EXTERNALLY", taskauthz.Input{Kind: taskauthz.KindSystem}, mustProps(t, props), true},
		{"system on a step for users", "PENDING_USER", taskauthz.Input{Kind: taskauthz.KindSystem}, mustProps(t, props), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			record := &store.TaskRecord{TaskID: "t1", CaseID: "c1", State: tc.state}
			got, err := NewExtension(testCatalog()).MayAct(context.Background(), record, tc.in, tc.props)
			if err != nil {
				t.Fatalf("MayAct: %v", err)
			}
			if got != tc.want {
				t.Errorf("MayAct = %v, want %v", got, tc.want)
			}
		})
	}
}

// A denial is an answer; a failure to decide is an error.
func TestExtension_MayActErrors(t *testing.T) {
	record := &store.TaskRecord{TaskID: "t1", CaseID: "c1", State: "PENDING_USER"}
	in := taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Applicant"}, OwnedRoles: ownedFn(nil, context.DeadlineExceeded, new(int))}
	props := mustProps(t, map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}})

	if _, err := NewExtension(testCatalog()).MayAct(context.Background(), record, in, props); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("failed ownership lookup: err = %v, want it returned", err)
	}
	if _, err := NewExtension(testCatalog()).MayAct(context.Background(), record, in, json.RawMessage(`{not json`)); err == nil {
		t.Error("malformed properties: MayAct succeeded")
	}
}

func TestExtension_MayActOnStep(t *testing.T) {
	applicantRule := mustProps(t, map[string]map[string][]string{"PENDING_USER": {"submit": {"applicant"}}})
	agentRule := mustProps(t, map[string]map[string][]string{"PENDING_USER": {"submit": {"agent"}}})
	authz := func(phase types.ExecutionPhase, props json.RawMessage) types.ExtensionConfig {
		return types.ExtensionConfig{ID: ExtAuthz, Phase: phase, Properties: props}
	}
	applicant := taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Applicant"}, OwnedRoles: ownedFn(map[string]bool{"applicant": true}, nil, new(int))}

	tests := []struct {
		name       string
		extensions []types.ExtensionConfig
		want       bool
		wantErr    error
	}{
		{name: "an authz extension that allows the caller", extensions: []types.ExtensionConfig{authz(types.PhasePreResume, applicantRule)}, want: true},
		// Core runs them all, so every one must allow the caller.
		{name: "one of two authz extensions refuses", extensions: []types.ExtensionConfig{authz(types.PhasePreResume, applicantRule), authz(types.PhasePreResume, agentRule)}},
		{name: "one that refuses", extensions: []types.ExtensionConfig{authz(types.PhasePreResume, agentRule)}},
		// None of these checks who submits, so the task manager refuses the step as not guarded.
		{name: "an authz extension after the step resumes", extensions: []types.ExtensionConfig{authz(types.PhasePostResume, applicantRule)}, wantErr: orchestrator.ErrStepNotGuarded},
		{name: "another extension", extensions: []types.ExtensionConfig{{ID: "audit", Phase: types.PhasePreResume, Properties: applicantRule}}, wantErr: orchestrator.ErrStepNotGuarded},
		{name: "no extensions", wantErr: orchestrator.ErrStepNotGuarded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			record := &store.TaskRecord{TaskID: "t1", CaseID: "c1", State: "PENDING_USER"}
			got, err := NewExtension(testCatalog()).MayActOnStep(context.Background(), record, applicant, types.StepTemplate{ID: "x", Extensions: tc.extensions})
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("MayActOnStep err = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("MayActOnStep = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("a failure to decide", func(t *testing.T) {
		record := &store.TaskRecord{TaskID: "t1", CaseID: "c1", State: "PENDING_USER"}
		failing := taskauthz.Input{Kind: taskauthz.KindUser, Roles: []string{"Applicant"}, OwnedRoles: ownedFn(nil, context.DeadlineExceeded, new(int))}
		step := types.StepTemplate{Extensions: []types.ExtensionConfig{authz(types.PhasePreResume, applicantRule)}}
		if _, err := NewExtension(testCatalog()).MayActOnStep(context.Background(), record, failing, step); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want the ownership lookup's", err)
		}
	})
}
