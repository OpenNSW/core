// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package readauthz decides whether a caller may read a task, and resolves the
// per-role claims that shape what they see inside it.
//
// It is the read-side counterpart of the task-step authorization extension, and
// exists as its own package rather than a task extension because core has no read
// hook — extensions only fire on CompleteTaskStep. Like the write-side evaluator
// it is pure: Layer 1 (the authzgate package) resolves the caller's identity
// and a lazy ownership resolver into a taskauthz.Input, and this package matches
// that against the catalog and the task's template. It touches no domain
// service and reads no configuration file.
//
// Eligibility — holding a role and owning the task's case in it — is
// decided by taskauthz, shared with the write path. What this package adds is
// that a read selects *content* rather than deciding one yes/no question, so it
// cannot simply take any match.
//
// One caller can be eligible for more than one role: an organization acting as its
// own agent, whose user holds both the applicant and the agent role, is eligible
// for both on its own cases. Since visibility rules only ever AND, two true claims
// would render two mutually contradictory sections at once ("here is the form"
// beside "waiting for your agent"). So when a task template declares read.roles,
// that list is a precedence order: the caller acts as the first role in it they
// are eligible for, and exactly one claim is true. A template that declares no
// read.roles has expressed no precedence, so every eligible role's claim is
// reported — safe only when its render config has no per-role sections to
// disagree.
//
// The package holds no state: the catalog is passed per call, so there is nothing
// to construct and no boot-time failure path.
package readauthz

import (
	"context"
	"errors"
	"log/slog"

	"github.com/OpenNSW/core/platform/taskauthz"
)

// ClaimPrefix namespaces ownership claims inside a render config's
// visibleWhen.requireClaim, leaving room for claims that are not about roles.
const ClaimPrefix = "role:"

// ErrDenied means the caller may not read this task. Handlers must translate it
// to a 404 (not a 403), so a denied read is indistinguishable from a task that
// does not exist and cannot be used to probe which task ids are real.
var ErrDenied = errors.New("task read authz: denied")

// ClaimKey returns the claim key a render config uses to gate a section on a
// catalog role. Keys are matched case-sensitively by uiprojector, so this is the
// single place the spelling is decided.
func ClaimKey(role string) string { return ClaimPrefix + role }

// Resolve decides whether the caller may read a task of case caseID, and if so
// returns the claims that shape their view of it. readRoles is the task template's
// read.roles: the logical catalog roles allowed to read the task, in precedence
// order (a caller eligible for several acts as the first one listed). An empty list
// means any role that owns the case may read it, with no precedence applied. It
// returns ErrDenied when they may not; any other error is a real failure, not a
// denial, and must not be answered as one.
//
// The returned map always carries one entry per catalog role, denials included as
// false: uiprojector treats a claim a blueprint references but the caller never
// populated as a caller bug and fails the whole render, so a partially populated
// map would turn a policy decision into a 500.
//
// A catalog defining no roles denies every caller: the fail-closed answer.
func Resolve(ctx context.Context, cat taskauthz.Catalog, in taskauthz.Input, readRoles []string, caseID string) (map[string]bool, error) {
	allowed, declared := allowedRoles(ctx, cat, readRoles)

	// Only the admitted roles can ever yield a true claim, so eligibility is
	// resolved for those alone: a caller holding none of them is denied without a
	// database lookup.
	eligible, err := cat.Eligible(ctx, in, caseID, allowed)
	if err != nil {
		return nil, err
	}

	claims := make(map[string]bool, len(cat.Roles))
	for _, name := range cat.RoleNames() {
		claims[ClaimKey(name)] = false
	}

	if !declared {
		// No precedence was expressed, so report every role the caller is eligible
		// for and admit them if that is any role at all.
		admitted := false
		for _, name := range allowed {
			if eligible.Allows(name) {
				claims[ClaimKey(name)] = true
				admitted = true
			}
		}
		if !admitted {
			return nil, ErrDenied
		}
		return claims, nil
	}

	// read.roles is a precedence order: act as the first listed role the caller is
	// eligible for, so at most one claim is ever true and per-role sections cannot
	// contradict each other.
	for _, name := range allowed {
		if eligible.Allows(name) {
			claims[ClaimKey(name)] = true
			return claims, nil
		}
	}
	return nil, ErrDenied
}

// allowedRoles returns the logical role names readRoles admits and whether the task
// template declared any. When it did, the order is the caller's precedence
// order; when it did not, every catalog role is admitted in no meaningful order.
//
// A name the catalog does not define cannot be owned by anyone, so it is dropped
// and logged — the artifacts' CI is the place that rejects it.
func allowedRoles(ctx context.Context, cat taskauthz.Catalog, readRoles []string) ([]string, bool) {
	if len(readRoles) == 0 {
		return cat.RoleNames(), false
	}

	names := make([]string, 0, len(readRoles))
	for _, name := range readRoles {
		if _, ok := cat.Roles[name]; !ok {
			slog.WarnContext(ctx, "readauthz: task template allows a role the catalog does not define; ignoring it",
				"role", name)
			continue
		}
		names = append(names, name)
	}
	return names, true
}
