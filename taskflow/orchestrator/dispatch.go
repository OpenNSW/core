// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package orchestrator

import (
	"context"
	"fmt"

	"github.com/OpenNSW/core/artifact/adapter/types"
	"github.com/OpenNSW/core/shared/deepcopy"
	"github.com/OpenNSW/core/taskflow/extensions"
	"github.com/OpenNSW/core/taskflow/store"
)

// Dispatcher runs the extensions whose mode is ASYNC (types.ModeAsync), whatever phase they are
// declared in. Dispatch must not block the caller on run: the operation that fired the phase
// carries on, and returns, without waiting for them.
//
// run executes the phase's ASYNC extensions, in order, and logs their errors; it never fails. The
// context passed to Dispatch carries the caller's values but is never cancelled.
//
// The default runs each dispatch in its own goroutine, best effort: a process that stops before
// run finishes loses it. Supply your own with WithDispatcher to bound concurrency, recover panics,
// or run ASYNC extensions synchronously in tests.
type Dispatcher interface {
	Dispatch(ctx context.Context, run func(context.Context))
}

// DispatcherFunc adapts a function to a Dispatcher.
type DispatcherFunc func(ctx context.Context, run func(context.Context))

// Dispatch calls f(ctx, run).
func (f DispatcherFunc) Dispatch(ctx context.Context, run func(context.Context)) { f(ctx, run) }

// goDispatcher is the default Dispatcher: one goroutine per dispatch.
type goDispatcher struct{}

func (goDispatcher) Dispatch(ctx context.Context, run func(context.Context)) { go run(ctx) }

// phaseSpec is what the orchestrator knows about a phase. Two separate questions decide how an
// extension runs:
//   - its mode (from the template, or the phase's default) says whether the caller waits for it;
//   - the phase says whether a failure can still refuse the call, which is only so for a phase
//     that runs before the change it guards.
type phaseSpec struct {
	// defaultMode is the mode of an extension whose config sets none. It keeps templates written
	// before modes existed behaving as they did.
	defaultMode types.ExecutionMode
	// canRefuse is true for a phase that runs before its change is committed: a SYNC extension's
	// error (or a SYNC extension that is not registered) is returned and the call aborts. In a
	// phase that runs after, the change cannot be undone, so the error is logged instead.
	canRefuse bool
}

// phaseSpecs lists every phase fire accepts. A new phase is one entry here and one in types'
// phase scopes, which say which template declares it; TestPhaseSpecs_MatchTypes checks the two
// list the same phases.
var phaseSpecs = map[types.ExecutionPhase]phaseSpec{
	types.PhasePreResume:  {defaultMode: types.ModeSync, canRefuse: true},
	types.PhasePostResume: {defaultMode: types.ModeAsync, canRefuse: false},
	// The task phases run after their change (the row is created or marked completed), so
	// nothing can be refused.
	types.PhaseTaskStarted:   {defaultMode: types.ModeAsync, canRefuse: false},
	types.PhaseTaskCompleted: {defaultMode: types.ModeAsync, canRefuse: false},
}

// effectiveMode is cfg's mode, or the phase's default when cfg sets none.
func (s phaseSpec) effectiveMode(cfg types.ExtensionConfig) types.ExecutionMode {
	if cfg.Mode != "" {
		return cfg.Mode
	}
	return s.defaultMode
}

// split returns the extensions among cfgs declared in phase, in their declared order, divided by
// effective mode. Only an explicit ASYNC goes to the Dispatcher: a mode that is neither SYNC nor
// ASYNC (template load rejects it, but a template built in code skips load) runs SYNC, so a
// guard never silently stops guarding.
func (s phaseSpec) split(phase types.ExecutionPhase, cfgs []types.ExtensionConfig) (syncCfgs, asyncCfgs []types.ExtensionConfig) {
	for _, cfg := range cfgs {
		if cfg.Phase != phase {
			continue
		}
		if s.effectiveMode(cfg) == types.ModeAsync {
			asyncCfgs = append(asyncCfgs, cfg)
		} else {
			syncCfgs = append(syncCfgs, cfg)
		}
	}
	return syncCfgs, asyncCfgs
}

// fire runs the extensions among cfgs that are declared in phase, each by its effective mode. It
// is a no-op when the TaskManager has no extensions registry or none of cfgs is in phase.
//
// The SYNC extensions run first, inline, and the ASYNC ones are handed to the Dispatcher only once
// they have all finished. In a phase that can refuse, a SYNC failure returns before anything is
// dispatched, so no ASYNC extension runs for a call a SYNC extension refused. But fire returns
// before the caller has made its change, so the caller can still reject the call afterwards (the
// workflow finds the step stale, say), and the ASYNC ones have by then been dispatched for a call
// that never took effect. In one that cannot, the failure is logged and the ASYNC ones are still
// dispatched: the change they report has happened.
//
// Each group gets its own deep copies of record and payload, so no extension can change what the
// caller persists or sends to the workflow, a SYNC extension's changes never reach an ASYNC one,
// and a dispatched run shares no maps with the caller. The copies are deepcopy.Map's: they cover
// JSON-shaped values, and a typed container (a []string, say) is shared, not copied. The context
// every extension receives carries an extensions.Invocation naming phase.
//
// fire returns an error only when a SYNC extension fails in a phase that can refuse, or for an
// unknown phase, which is a programming error in the orchestrator.
func (tm *TaskManager) fire(ctx context.Context, phase types.ExecutionPhase, record store.TaskRecord, payload map[string]any, cfgs []types.ExtensionConfig) error {
	spec, known := phaseSpecs[phase]
	if !known {
		return fmt.Errorf("fire extensions: unknown phase %q", phase)
	}
	if tm.extensionsRegistry == nil {
		return nil
	}
	syncCfgs, asyncCfgs := spec.split(phase, cfgs)
	if len(syncCfgs) == 0 && len(asyncCfgs) == 0 {
		return nil
	}

	ctx = extensions.WithInvocation(ctx, extensions.Invocation{Phase: phase})

	if len(syncCfgs) > 0 {
		syncRecord := record.DeepCopy()
		if err := tm.runExtensions(ctx, &syncRecord, phase, syncCfgs, deepcopy.Map(payload), spec.canRefuse); err != nil {
			return err
		}
	}

	if len(asyncCfgs) > 0 {
		// Copied from the caller's values, not from the SYNC group's copies.
		asyncRecord := record.DeepCopy()
		asyncPayload := deepcopy.Map(payload)
		tm.dispatcher.Dispatch(context.WithoutCancel(ctx), func(ctx context.Context) {
			_ = tm.runExtensions(ctx, &asyncRecord, phase, asyncCfgs, asyncPayload, false)
		})
	}
	return nil
}

// runExtensions executes cfgs, all declared in phase, against record in order. When stopOnError is
// true the first failure aborts and is returned; otherwise failures are logged and execution
// continues.
func (tm *TaskManager) runExtensions(ctx context.Context, record *store.TaskRecord, phase types.ExecutionPhase, cfgs []types.ExtensionConfig, payload map[string]any, stopOnError bool) error {
	for _, extCfg := range cfgs {
		ext, registered := tm.extensionsRegistry.Get(extCfg.ID)
		if !registered {
			err := fmt.Errorf("%s extension %q configured but not registered", phase, extCfg.ID)
			if stopOnError {
				return err
			}
			tm.logger.ErrorContext(ctx, "extension not registered", "phase", phase, "extension_id", extCfg.ID)
			continue
		}
		if err := ext.Execute(ctx, record, payload, extCfg.Properties); err != nil {
			err = fmt.Errorf("%s extension %q failed: %w", phase, extCfg.ID, err)
			if stopOnError {
				return err
			}
			tm.logger.ErrorContext(ctx, "extension execution failed", "phase", phase, "extension_id", extCfg.ID, "error", err)
		}
	}
	return nil
}
