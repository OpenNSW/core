// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package authz provides the task-step authorization extension: a
// PRE_RESUME policy gate that decides whether the caller may run a command on a
// task at its current state.
//
// It is a pure evaluator. Layer 1 (the authzgate package) resolves the
// caller's identity and attaches it — together with a lazy ownership resolver —
// to the request context as a taskauthz.Input; this extension only matches that
// against the per-task policy and the catalog it is handed at construction. It
// reads no configuration file, resolves ownership only when a user rule actually
// needs it, and never touches domain services directly.
//
// Reads are guarded separately, by the readauthz package — core has no read
// hook, so only the write path can be an extension. Both share the principal
// types and the eligibility rule in core/platform/taskauthz.
package authz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/OpenNSW/core/artifact/adapter/types"
	"github.com/OpenNSW/core/platform/taskauthz"
	"github.com/OpenNSW/core/taskflow/orchestrator"
	"github.com/OpenNSW/core/taskflow/store"
)

// Sentinel errors mapped to HTTP status by the task handler. errors.Is still
// matches after the orchestrator wraps them with %w; any other error is a 500.
var (
	ErrUnauthenticated = errors.New("task authz: unauthenticated")
	ErrForbidden       = errors.New("task authz: forbidden")
)

// Extension is the PRE_RESUME task extension enforcing, per task state and
// command, which principals may advance a task: users by token role + resolved
// ownership, M2M clients by client id, and this service's own in-process callers
// by the reserved name taskauthz.SystemPrincipal. It is deny-by-default.
type Extension struct {
	catalog taskauthz.Catalog
}

// NewExtension builds the extension. The catalog is its only dependency.
func NewExtension(catalog taskauthz.Catalog) *Extension {
	return &Extension{catalog: catalog}
}

// rules is the per-task config carried in the extension properties:
// state -> command -> [logical principal names].
type rules map[string]map[string][]string

// Execute runs in the PRE_RESUME phase, before the task resumes; a non-nil
// return aborts the step.
func (e *Extension) Execute(ctx context.Context, record *store.TaskRecord, payload map[string]any, properties json.RawMessage) error {
	// Absent rules mean nothing is permitted here — deny (403) rather than
	// surfacing the unmarshal failure as a 500.
	if len(properties) == 0 {
		return fmt.Errorf("%w: no authorization rules configured for task %q", ErrForbidden, record.TaskID)
	}
	r, err := parseRules(record, properties)
	if err != nil {
		return err
	}

	command, _ := payload["__command"].(string)

	// Deny-by-default: a (state, command) with no rule is not permitted here.
	allowed := r[record.State][command]
	if len(allowed) == 0 {
		return fmt.Errorf("%w: command %q is not permitted in state %q", ErrForbidden, command, record.State)
	}

	in, ok := taskauthz.InputFromContext(ctx)
	if !ok {
		return ErrUnauthenticated
	}
	return e.authorize(ctx, record, in, allowed)
}

// MayAct reports whether in, the caller, may run some command on record in
// its current state: what Execute decides for one command, asked of them all.
// properties are the extension's properties on record's active step. No rules,
// or none for the state, mean the caller may not. Only an error that is not a
// denial, such as a failed ownership lookup, is returned.
func (e *Extension) MayAct(ctx context.Context, record *store.TaskRecord, in taskauthz.Input, properties json.RawMessage) (bool, error) {
	if len(properties) == 0 {
		return false, nil
	}
	r, err := parseRules(record, properties)
	if err != nil {
		return false, err
	}
	var allowed []string
	for _, names := range r[record.State] {
		allowed = append(allowed, names...)
	}
	if len(allowed) == 0 {
		return false, nil
	}
	// Any one allowed name suffices, as it does for a single command.
	switch err := e.authorize(ctx, record, in, allowed); {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrForbidden), errors.Is(err, ErrUnauthenticated):
		return false, nil
	default:
		return false, err
	}
}

// MayActOnStep reports whether in, the caller, may act on record's active step,
// whose template is step: whether every PRE_RESUME authz extension on it lets
// the caller run some command in the task's current state, as core runs them
// all before a submission. A step with none is one no one may act on: it
// returns orchestrator.ErrStepNotGuarded, the error the task manager refuses it
// with (core's WithRequiredPreResumeExtensions).
func (e *Extension) MayActOnStep(ctx context.Context, record *store.TaskRecord, in taskauthz.Input, step types.StepTemplate) (bool, error) {
	declared := false
	for _, ext := range step.Extensions {
		if ext.ID != ExtAuthz || ext.Phase != types.PhasePreResume {
			continue
		}
		declared = true
		if ok, err := e.MayAct(ctx, record, in, ext.Properties); err != nil || !ok {
			return false, err
		}
	}
	if !declared {
		return false, fmt.Errorf("%w: step template %q", orchestrator.ErrStepNotGuarded, step.ID)
	}
	return true, nil
}

func parseRules(record *store.TaskRecord, properties json.RawMessage) (rules, error) {
	var r rules
	if err := json.Unmarshal(properties, &r); err != nil {
		return nil, fmt.Errorf("task authz: invalid properties for task %q: %w", record.TaskID, err)
	}
	return r, nil
}

// authorize allows the call iff in may act as one of the allowed names.
func (e *Extension) authorize(ctx context.Context, record *store.TaskRecord, in taskauthz.Input, allowed []string) error {
	switch in.Kind {
	case taskauthz.KindUser:
		return e.authorizeUser(ctx, record, in, allowed)
	case taskauthz.KindClient:
		return e.authorizeClient(in, allowed)
	case taskauthz.KindSystem:
		return authorizeSystem(allowed)
	default:
		return ErrUnauthenticated
	}
}

// authorizeSystem allows an in-process caller iff the rule names the reserved
// system principal. Nothing else lets it through: it holds no role and is no
// client, so a rule naming only users or clients refuses it like anyone else.
func authorizeSystem(allowed []string) error {
	for _, name := range allowed {
		if name == taskauthz.SystemPrincipal {
			return nil
		}
	}
	return fmt.Errorf("%w: the rule does not allow %q", ErrForbidden, taskauthz.SystemPrincipal)
}

// authorizeUser allows the call iff the caller may act as some allowed name —
// they hold its token role and their organization owns the task's case in
// that role. Because a write is one yes/no decision, any single match suffices;
// the read path, which selects content rather than deciding, instead resolves a
// single acting role.
func (e *Extension) authorizeUser(ctx context.Context, record *store.TaskRecord, in taskauthz.Input, allowed []string) error {
	// Eligible resolves ownership only if the caller holds one of the allowed
	// roles, so the common denial below costs no database lookup.
	eligible, err := e.catalog.Eligible(ctx, in, record.CaseID, allowed)
	if err != nil {
		return fmt.Errorf("task authz: %w", err)
	}
	if !eligible.HoldsAny(allowed) {
		return fmt.Errorf("%w: caller holds no role allowed for this command", ErrForbidden)
	}
	// A user principal reaching here with no resolver means Layer 1 attached none
	// — a wiring bug. Say so rather than reporting it as "does not own".
	if in.OwnedRoles == nil {
		return fmt.Errorf("%w: ownership could not be resolved", ErrForbidden)
	}
	if eligible.Any(allowed) {
		return nil
	}
	return fmt.Errorf("%w: caller's organization does not own this task in the required role", ErrForbidden)
}

// authorizeClient allows the call iff some allowed name is a catalog client whose
// mapped client id equals the caller's client id.
func (e *Extension) authorizeClient(in taskauthz.Input, allowed []string) error {
	for _, name := range allowed {
		if want, isClient := e.catalog.Clients[name]; isClient && want != "" && want == in.ClientID {
			return nil
		}
	}
	return fmt.Errorf("%w: client %q is not permitted for this command", ErrForbidden, in.ClientID)
}
