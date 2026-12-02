// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package authzgate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/caseparty"
	"github.com/OpenNSW/core/platform/taskauthz"
)

// fakeOwnership stands in for *caseparty.Repository: holders maps an OU handle to the
// roles it holds on every case.
type fakeOwnership struct {
	holders map[string][]string
	err     error
	calls   int
	parties []caseparty.Ref
}

func (f *fakeOwnership) RolesOf(_ context.Context, _ string, parties ...caseparty.Ref) (map[string]bool, error) {
	f.calls++
	f.parties = parties
	if f.err != nil {
		return nil, f.err
	}
	roles := map[string]bool{}
	for _, p := range parties {
		for _, role := range f.holders[p.ID] {
			roles[role] = true
		}
	}
	return roles, nil
}

// owns builds a fakeOwnership where applicant holds "applicant" and agent holds "agent".
func owns(applicant, agent string) *fakeOwnership {
	holders := map[string][]string{}
	if applicant != "" {
		holders[applicant] = append(holders[applicant], "applicant")
	}
	if agent != "" {
		holders[agent] = append(holders[agent], "agent")
	}
	return &fakeOwnership{holders: holders}
}

// mustNewMiddleware builds a Middleware, failing the test immediately if
// construction errors.
func mustNewMiddleware(t *testing.T, ownership CaseRoles) *Middleware {
	t.Helper()
	mw, err := NewMiddleware(ownership)
	if err != nil {
		t.Fatalf("NewMiddleware: %v", err)
	}
	return mw
}

// attachedInput drives the middleware with a Principal and returns the Input
// the downstream handler observes.
func attachedInput(mw *Middleware, p *authn.Principal) (taskauthz.Input, bool) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/task-1", nil)
	if p != nil {
		r = r.WithContext(authn.ContextWithPrincipal(r.Context(), p))
	}
	var got taskauthz.Input
	var present bool
	next := http.HandlerFunc(func(_ http.ResponseWriter, rr *http.Request) {
		got, present = taskauthz.InputFromContext(rr.Context())
	})
	mw.Handler(next).ServeHTTP(httptest.NewRecorder(), r)
	return got, present
}

func TestMiddleware_Client(t *testing.T) {
	own := &fakeOwnership{}
	in, ok := attachedInput(mustNewMiddleware(t, own), &authn.Principal{Kind: authn.KindClient, ClientID: "REVIEWER_CLIENT"})

	if !ok || in.Kind != taskauthz.KindClient || in.ClientID != "REVIEWER_CLIENT" {
		t.Fatalf("got %+v ok=%v", in, ok)
	}
	if in.OwnedRoles != nil {
		t.Error("client Input must not carry an ownership resolver")
	}
	if own.calls != 0 {
		t.Errorf("client must not trigger lookups: ownership=%d", own.calls)
	}
}

func TestMiddleware_Unauthenticated(t *testing.T) {
	if _, ok := attachedInput(mustNewMiddleware(t, &fakeOwnership{}), nil); ok {
		t.Fatal("want no Input for unauthenticated request")
	}
}

func TestMiddleware_UserResolverIsLazy(t *testing.T) {
	own := owns("applicant-co", "agent-co")
	in, ok := attachedInput(mustNewMiddleware(t, own), userCtx("applicant-co", "Applicant"))

	if !ok || in.Kind != taskauthz.KindUser || in.OwnedRoles == nil {
		t.Fatalf("got %+v ok=%v", in, ok)
	}
	// Attaching the Input must not have touched the DB.
	if own.calls != 0 {
		t.Fatalf("resolver ran eagerly: ownership=%d", own.calls)
	}

	owned, err := in.OwnedRoles(context.Background(), "c1")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if own.calls != 1 {
		t.Errorf("expected one lookup, got %d", own.calls)
	}
	if !owned["applicant"] || owned["agent"] {
		t.Errorf("owned = %v, want applicant only", owned)
	}
}

func TestMiddleware_UserResolverCases(t *testing.T) {
	const applicantOU, agentOU = "applicant-co", "agent-co"

	tests := []struct {
		name      string
		ownership *fakeOwnership
		ouHandle  string
		wantOwned map[string]bool
		wantErr   bool
	}{
		{"owns as agent", owns(applicantOU, agentOU), agentOU, map[string]bool{"agent": true}, false},
		{"owns as both", owns(applicantOU, applicantOU), applicantOU, map[string]bool{"applicant": true, "agent": true}, false},
		{"owns nothing", owns(applicantOU, agentOU), "other-ou", map[string]bool{}, false},
		// A reviewing organization's officers own a case in the role its OU holds on it.
		{"reviewer OU", &fakeOwnership{holders: map[string][]string{"reviewer-org": {"officer"}}}, "reviewer-org", map[string]bool{"officer": true}, false},
		{"ownership error", &fakeOwnership{err: context.DeadlineExceeded}, applicantOU, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in, _ := attachedInput(mustNewMiddleware(t, tc.ownership), userCtx(tc.ouHandle, "Agent"))
			owned, err := in.OwnedRoles(context.Background(), "c1")
			if tc.wantErr {
				if err == nil {
					t.Fatal("want error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if len(owned) != len(tc.wantOwned) {
				t.Fatalf("owned = %v, want %v", owned, tc.wantOwned)
			}
			for k, v := range tc.wantOwned {
				if owned[k] != v {
					t.Errorf("owned[%q] = %v, want %v", k, owned[k], v)
				}
			}
		})
	}
}

func TestMiddleware_UserResolverShortCircuits(t *testing.T) {
	t.Run("empty ou handle skips the lookup", func(t *testing.T) {
		own := owns("applicant-co", "")
		in, _ := attachedInput(mustNewMiddleware(t, own), userCtx("", "Applicant"))
		owned, err := in.OwnedRoles(context.Background(), "c1")
		if err != nil || len(owned) != 0 {
			t.Fatalf("owned=%v err=%v, want empty/nil", owned, err)
		}
		if own.calls != 0 {
			t.Errorf("expected no lookup, got %d", own.calls)
		}
	})

	t.Run("empty case id skips the lookup", func(t *testing.T) {
		own := owns("applicant-co", "")
		in, _ := attachedInput(mustNewMiddleware(t, own), userCtx("applicant-co", "Applicant"))
		owned, err := in.OwnedRoles(context.Background(), "")
		if err != nil || len(owned) != 0 {
			t.Fatalf("owned=%v err=%v, want empty/nil", owned, err)
		}
		if own.calls != 0 {
			t.Errorf("expected no lookup, got %d", own.calls)
		}
	})
}

// The dependency is required: a nil one would panic on the first request.
func TestNewMiddleware_RequiresDependencies(t *testing.T) {
	if _, err := NewMiddleware(nil); err == nil {
		t.Error("NewMiddleware(nil roles) = nil error, want one")
	}
}

// The resolver asks for the roles of the caller's OU, the party an applicant, an agent or
// a reviewing organization owns a case as.
func TestMiddleware_AsksForCallerOU(t *testing.T) {
	own := owns("applicant-co", "")
	in, _ := attachedInput(mustNewMiddleware(t, own), userCtx("applicant-co", "Applicant"))
	if _, err := in.OwnedRoles(context.Background(), "c1"); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := []caseparty.Ref{caseparty.OU("applicant-co")}
	if len(own.parties) != 1 || own.parties[0] != want[0] {
		t.Errorf("parties = %v, want %v", own.parties, want)
	}
}

func userCtx(ouHandle string, roles ...string) *authn.Principal {
	return &authn.Principal{Kind: authn.KindUser, OUHandle: ouHandle, Roles: roles}
}

// A user carries their internal user id, the holder a claim is recorded under. A
// client has none.
func TestMiddleware_UserCarriesUserID(t *testing.T) {
	mw := mustNewMiddleware(t, &fakeOwnership{})
	p := userCtx("applicant-co", "Applicant")
	p.UserID = "user-1"
	in, ok := attachedInput(mw, p)
	if !ok || in.UserID != "user-1" {
		t.Errorf("user input = %+v, ok = %v; want UserID user-1", in, ok)
	}
	client, _ := attachedInput(mw, &authn.Principal{Kind: authn.KindClient, ClientID: "REVIEWER_CLIENT"})
	if client.UserID != "" {
		t.Errorf("client input = %+v, want no user id", client)
	}
}
