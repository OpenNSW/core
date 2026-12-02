// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package readauthz

import (
	"context"
	"errors"
	"testing"

	"github.com/OpenNSW/core/platform/taskauthz"
)

// noPolicy declares no read.roles, so no precedence applies.
var noPolicy []string

var testCatalog = taskauthz.Catalog{
	Roles:   map[string]string{"applicant": "Applicant", "agent": "Agent"},
	Clients: map[string]string{"reviewer": "REVIEWER_CLIENT"},
}

// ownedBy returns a resolver reporting the given ownership, counting calls so
// tests can assert the deny paths never touch the database.
func ownedBy(owned map[string]bool, calls *int) taskauthz.OwnedRolesFunc {
	return func(context.Context, string) (map[string]bool, error) {
		*calls++
		return owned, nil
	}
}

func userInput(heldRoles []string, owned map[string]bool, calls *int) taskauthz.Input {
	return taskauthz.Input{
		Kind:       taskauthz.KindUser,
		Roles:      heldRoles,
		OwnedRoles: ownedBy(owned, calls),
	}
}

func assertClaims(t *testing.T, got, want map[string]bool) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want exactly the keys %v", got, want)
	}
	for key, w := range want {
		if got[key] != w {
			t.Errorf("claims[%q] = %v, want %v", key, got[key], w)
		}
	}
}

// A catalog with no roles makes nobody eligible, so every read must be denied
// rather than waved through.
func TestResolve_EmptyCatalogDenies(t *testing.T) {
	calls := 0
	in := userInput([]string{"Applicant"}, map[string]bool{"applicant": true}, &calls)

	_, err := Resolve(context.Background(), taskauthz.Catalog{Clients: testCatalog.Clients}, in, noPolicy, "case-1")
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("got %v, want ErrDenied", err)
	}
}

// Eligibility is held-role AND owned-slot. Every case below fixes one and varies
// the other, so a regression dropping either conjunct fails here.
func TestResolve_RoleTiedOwnership(t *testing.T) {
	tests := []struct {
		name         string
		heldRoles    []string
		owned        map[string]bool
		wantClaims   map[string]bool
		wantDenied   bool
		wantResolves int
	}{
		{
			name:         "applicant at the applicant company is eligible as applicant only",
			heldRoles:    []string{"Applicant"},
			owned:        map[string]bool{"applicant": true, "agent": false},
			wantClaims:   map[string]bool{"role:applicant": true, "role:agent": false},
			wantResolves: 1,
		},
		{
			name:         "agent at the agent company is eligible as agent only",
			heldRoles:    []string{"Agent"},
			owned:        map[string]bool{"applicant": false, "agent": true},
			wantClaims:   map[string]bool{"role:applicant": false, "role:agent": true},
			wantResolves: 1,
		},
		{
			// The company sits in the agent slot but the caller holds no Agent role, so
			// they own nothing here.
			name:         "applicant-only token at the agent company is eligible for nothing",
			heldRoles:    []string{"Applicant"},
			owned:        map[string]bool{"applicant": false, "agent": true},
			wantDenied:   true,
			wantResolves: 1,
		},
		{
			// A company acting as its own agent fills both slots; only the role it holds counts.
			name:         "company in both slots gets only the role it holds",
			heldRoles:    []string{"Agent"},
			owned:        map[string]bool{"applicant": true, "agent": true},
			wantClaims:   map[string]bool{"role:applicant": false, "role:agent": true},
			wantResolves: 1,
		},
		{
			name:         "both roles held and both slots owned is eligible for both",
			heldRoles:    []string{"Applicant", "Agent"},
			owned:        map[string]bool{"applicant": true, "agent": true},
			wantClaims:   map[string]bool{"role:applicant": true, "role:agent": true},
			wantResolves: 1,
		},
		{
			name:         "agent token before a agent is assigned is eligible for nothing",
			heldRoles:    []string{"Agent"},
			owned:        map[string]bool{"applicant": false, "agent": false},
			wantDenied:   true,
			wantResolves: 1,
		},
		{
			// No catalog role held, so nothing could be owned in any role: skip the
			// lookup rather than paying for a foregone conclusion.
			name:         "caller holding no catalog role never resolves ownership",
			heldRoles:    []string{"SomeOtherRole"},
			owned:        map[string]bool{"applicant": true, "agent": true},
			wantDenied:   true,
			wantResolves: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			in := userInput(tt.heldRoles, tt.owned, &calls)

			got, err := Resolve(context.Background(), testCatalog, in, noPolicy, "case-1")
			if tt.wantDenied {
				if !errors.Is(err, ErrDenied) {
					t.Fatalf("got (%v, %v), want ErrDenied", got, err)
				}
			} else {
				if err != nil {
					t.Fatalf("Resolve: %v", err)
				}
				assertClaims(t, got, tt.wantClaims)
			}
			if calls != tt.wantResolves {
				t.Errorf("ownership resolved %d times, want %d", calls, tt.wantResolves)
			}
		})
	}
}

// Non-user principals own nothing, and saying so must not cost a lookup.
func TestResolve_NonUserPrincipalsDenyWithoutLookup(t *testing.T) {
	calls := 0

	for name, in := range map[string]taskauthz.Input{
		"client principal": {
			Kind:       taskauthz.KindClient,
			ClientID:   "REVIEWER_CLIENT",
			OwnedRoles: ownedBy(map[string]bool{"applicant": true, "agent": true}, &calls),
		},
		"no ownership func": {Kind: taskauthz.KindUser, Roles: []string{"Applicant"}},
		"unknown kind":      {},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Resolve(context.Background(), testCatalog, in, noPolicy, "case-1")
			if !errors.Is(err, ErrDenied) {
				t.Fatalf("got %v, want ErrDenied", err)
			}
		})
	}
	if calls != 0 {
		t.Errorf("ownership resolved %d times, want 0", calls)
	}
}

func TestResolve_OwnershipErrorIsNotADenial(t *testing.T) {
	sentinel := errors.New("boom")
	in := taskauthz.Input{
		Kind:  taskauthz.KindUser,
		Roles: []string{"Applicant"},
		OwnedRoles: func(context.Context, string) (map[string]bool, error) {
			return nil, sentinel
		},
	}

	_, err := Resolve(context.Background(), testCatalog, in, noPolicy, "case-1")
	if !errors.Is(err, sentinel) {
		t.Fatalf("got %v, want the resolver's error wrapped", err)
	}
	if errors.Is(err, ErrDenied) {
		t.Error("a failed ownership lookup must not be reported as a denial")
	}
}

// The dual-role case: a user holding Applicant and Agent at a company filling both
// slots is eligible for both, and would otherwise render two contradictory
// sections at once. read.roles order picks exactly one.
func TestResolve_ReadRolesOrderIsPrecedence(t *testing.T) {
	tests := []struct {
		name       string
		roles      []string
		heldRoles  []string
		owned      map[string]bool
		wantClaims map[string]bool
	}{
		{
			name:       "dual-role user acts as applicant when applicant is listed first",
			roles:      []string{"applicant", "agent"},
			heldRoles:  []string{"Applicant", "Agent"},
			owned:      map[string]bool{"applicant": true, "agent": true},
			wantClaims: map[string]bool{"role:applicant": true, "role:agent": false},
		},
		{
			name:       "the same user acts as agent when agent is listed first",
			roles:      []string{"agent", "applicant"},
			heldRoles:  []string{"Applicant", "Agent"},
			owned:      map[string]bool{"applicant": true, "agent": true},
			wantClaims: map[string]bool{"role:applicant": false, "role:agent": true},
		},
		{
			// Precedence only chooses among roles the caller is actually eligible
			// for; it never grants the higher-precedence one.
			name:       "precedence skips a listed role the caller is not eligible for",
			roles:      []string{"applicant", "agent"},
			heldRoles:  []string{"Agent"},
			owned:      map[string]bool{"applicant": true, "agent": true},
			wantClaims: map[string]bool{"role:applicant": false, "role:agent": true},
		},
		{
			name:       "a single-role user is unaffected by the order",
			roles:      []string{"agent", "applicant"},
			heldRoles:  []string{"Applicant"},
			owned:      map[string]bool{"applicant": true, "agent": false},
			wantClaims: map[string]bool{"role:applicant": true, "role:agent": false},
		},
		{
			// An undefined name cannot be owned by anyone, so it drops out of the
			// order without shadowing the real entry behind it.
			name:       "unknown names drop out of the precedence order",
			roles:      []string{"agnt", "applicant"},
			heldRoles:  []string{"Applicant", "Agent"},
			owned:      map[string]bool{"applicant": true, "agent": true},
			wantClaims: map[string]bool{"role:applicant": true, "role:agent": false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			in := userInput(tt.heldRoles, tt.owned, &calls)

			got, err := Resolve(context.Background(), testCatalog, in, tt.roles, "case-1")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			assertClaims(t, got, tt.wantClaims)

			trues := 0
			for _, v := range got {
				if v {
					trues++
				}
			}
			if trues != 1 {
				t.Errorf("got %d true claims %v, want exactly 1 when read.roles declares precedence", trues, got)
			}
		})
	}
}

func TestResolve_ReadRolesGatesAccess(t *testing.T) {
	tests := []struct {
		name       string
		roles      []string
		heldRoles  []string
		owned      map[string]bool
		wantDenied bool
	}{
		{
			name:      "listed role is eligible",
			roles:     []string{"applicant", "agent"},
			heldRoles: []string{"Applicant"},
			owned:     map[string]bool{"applicant": true},
		},
		{
			name:       "eligible role is not listed",
			roles:      []string{"agent"},
			heldRoles:  []string{"Applicant"},
			owned:      map[string]bool{"applicant": true},
			wantDenied: true,
		},
		{
			name:      "empty roles list falls back to any eligible role",
			roles:     []string{},
			heldRoles: []string{"Applicant"},
			owned:     map[string]bool{"applicant": true},
		},
		{
			name:      "no read.roles admits any eligible role",
			roles:     nil,
			heldRoles: []string{"Applicant"},
			owned:     map[string]bool{"applicant": true},
		},
		{
			name:       "a policy of only unknown names admits nobody",
			roles:      []string{"agnt"},
			heldRoles:  []string{"Applicant", "Agent"},
			owned:      map[string]bool{"applicant": true, "agent": true},
			wantDenied: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			in := userInput(tt.heldRoles, tt.owned, &calls)

			_, err := Resolve(context.Background(), testCatalog, in, tt.roles, "case-1")
			if tt.wantDenied {
				if !errors.Is(err, ErrDenied) {
					t.Fatalf("got %v, want ErrDenied", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
		})
	}
}

// uiprojector treats a claim its blueprint references but the caller never
// populated as a caller bug and fails the whole render. Every catalog role must
// therefore always be present, denials included.
func TestResolve_PopulatesEveryCatalogRole(t *testing.T) {
	calls := 0

	for name, roles := range map[string][]string{
		"no read policy":  noPolicy,
		"with precedence": {"agent", "applicant"},
	} {
		t.Run(name, func(t *testing.T) {
			in := userInput([]string{"Agent"}, map[string]bool{"agent": true}, &calls)
			got, err := Resolve(context.Background(), testCatalog, in, roles, "case-1")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			for role := range testCatalog.Roles {
				if _, ok := got[ClaimKey(role)]; !ok {
					t.Errorf("claim %q missing; every catalog role must be populated", ClaimKey(role))
				}
			}
		})
	}
}
