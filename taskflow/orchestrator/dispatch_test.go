// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/OpenNSW/core/artifact/adapter/types"
	"github.com/OpenNSW/core/shared/deepcopy"
	"github.com/OpenNSW/core/taskflow/extensions"
	"github.com/OpenNSW/core/taskflow/store"
)

// seen is what one extension run received.
type seen struct {
	inv     extensions.Invocation
	hasInv  bool
	record  store.TaskRecord
	payload map[string]any
}

// recordingExtension records every run and returns err.
type recordingExtension struct {
	runs []seen
	err  error
}

func (e *recordingExtension) Execute(ctx context.Context, record *store.TaskRecord, payload map[string]any, _ json.RawMessage) error {
	inv, ok := extensions.InvocationFrom(ctx)
	e.runs = append(e.runs, seen{inv: inv, hasInv: ok, record: record.DeepCopy(), payload: deepcopy.Map(payload)})
	// Mutations must not reach the row (the read-only contract).
	if record.Data != nil {
		record.Data["mutated"] = true
	}
	return e.err
}

// dispatchFixture is wakeUpFixture's task (step A, seq 4) on templateID, behind a TaskManager whose
// Dispatcher runs inline and counts its dispatches. "validator" (PRE_RESUME) and "logger"
// (POST_RESUME) are registered as recording extensions.
func dispatchFixture(t *testing.T, templateID string) (*TaskManager, *safeMockTaskStore, *recordingExtension, *recordingExtension, *int) {
	t.Helper()
	db := newSafeMockTaskStore()
	wakeUpFixture(t, db)
	withTemplate(templateID)(db)

	validator, logger := &recordingExtension{}, &recordingExtension{}
	extReg := extensions.NewRegistry()
	extReg.Register("validator", validator)
	extReg.Register("logger", logger)

	dispatches := new(int)
	sync := DispatcherFunc(func(ctx context.Context, run func(context.Context)) {
		*dispatches++
		run(ctx)
	})
	tm := NewTaskManager(db, newTestRegistry(), newTestPluginsRegistry(), extReg, &mockTemporalManager{}, noopCallback, noopRenderer{}, WithDispatcher(sync))
	return tm, db, validator, logger, dispatches
}

func TestCompleteTaskStep_ExtensionsReceiveTheirInvocation(t *testing.T) {
	tm, db, validator, logger, dispatches := dispatchFixture(t, "generic_user_input_with_extensions")

	if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"age": 20.0}); err != nil {
		t.Fatalf("CompleteTaskStep: %v", err)
	}

	if len(validator.runs) != 1 || len(logger.runs) != 1 || *dispatches != 1 {
		t.Fatalf("validator runs = %d, logger runs = %d, dispatches = %d; want 1 each", len(validator.runs), len(logger.runs), *dispatches)
	}
	want := map[*recordingExtension]extensions.Invocation{
		validator: {Phase: types.PhasePreResume},
		logger:    {Phase: types.PhasePostResume},
	}
	for ext, inv := range want {
		if got := ext.runs[0]; !got.hasInv || got.inv != inv {
			t.Errorf("invocation = %+v (present %v), want %+v", got.inv, got.hasInv, inv)
		}
	}

	// The post-resume extension sees the submission; neither extension's mutation reaches the row.
	if form, _ := logger.runs[0].record.Data["form"].(map[string]any); form["age"] != 20.0 {
		t.Errorf("post-resume record data = %v, want the submission under \"form\"", logger.runs[0].record.Data)
	}
	if _, mutated := wakeRow(t, db).Data["mutated"]; mutated {
		t.Error("an extension's mutation of the record reached the row")
	}
}

func TestCompleteTaskStep_RefusedGuardDispatchesNothing(t *testing.T) {
	tm, db, validator, logger, dispatches := dispatchFixture(t, "generic_user_input_with_extensions")
	validator.err = errors.New("refused")
	before := wakeRow(t, db)

	if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"age": 20.0}); err == nil {
		t.Fatal("CompleteTaskStep succeeded, want the guard's refusal")
	}
	if *dispatches != 0 || len(logger.runs) != 0 {
		t.Errorf("dispatches = %d, logger runs = %d; a refused step must notify nothing", *dispatches, len(logger.runs))
	}
	if !reflect.DeepEqual(wakeRow(t, db), before) {
		t.Error("a refused step changed the row")
	}
}

// A step that declares no post-resume extension does not dispatch an empty run.
func TestCompleteTaskStep_NothingDeclaredDispatchesNothing(t *testing.T) {
	tm, _, _, _, dispatches := dispatchFixture(t, "generic_user_input")

	if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"x": 1}); err != nil {
		t.Fatalf("CompleteTaskStep: %v", err)
	}
	if *dispatches != 0 {
		t.Errorf("dispatches = %d, want 0", *dispatches)
	}
}

func TestSaveDraft_GuardReceivesItsInvocation(t *testing.T) {
	tm, _, validator, logger, dispatches := dispatchFixture(t, "draft_user_input")

	if err := tm.SaveDraft(context.Background(), wakeTaskID, stepA, map[string]any{"x": 1}); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	want := extensions.Invocation{Phase: types.PhasePreResume}
	if len(validator.runs) != 1 || validator.runs[0].inv != want {
		t.Errorf("validator runs = %+v, want one with %+v", validator.runs, want)
	}
	// A draft never runs the post-resume extensions.
	if *dispatches != 0 || len(logger.runs) != 0 {
		t.Errorf("dispatches = %d, logger runs = %d; want 0", *dispatches, len(logger.runs))
	}
}

func TestFire_NoRegistryRunsNothing(t *testing.T) {
	tm, _, _, _, dispatches := dispatchFixture(t, "generic_user_input_with_extensions")
	tm.extensionsRegistry = nil
	cfgs := []types.ExtensionConfig{{ID: "logger", Phase: types.PhasePostResume}}

	if err := tm.fire(context.Background(), types.PhasePostResume, store.TaskRecord{}, nil, cfgs); err != nil {
		t.Fatalf("fire: %v", err)
	}
	if *dispatches != 0 {
		t.Errorf("dispatches = %d, want 0", *dispatches)
	}
}

func TestFire_UnknownPhase(t *testing.T) {
	tm, _, _, _, _ := dispatchFixture(t, "generic_user_input_with_extensions")
	cfgs := []types.ExtensionConfig{{ID: "logger", Phase: "NOT_A_PHASE"}}

	if err := tm.fire(context.Background(), "NOT_A_PHASE", store.TaskRecord{}, nil, cfgs); err == nil {
		t.Error("fire accepted an unknown phase")
	}
}

// A notify phase outlives the request that fired it: the dispatched context is never cancelled.
func TestFire_DispatchedContextIsNotCancelled(t *testing.T) {
	tm, _, _, _, _ := dispatchFixture(t, "generic_user_input_with_extensions")
	dispatchedErr := errors.New("not dispatched")
	tm.dispatcher = DispatcherFunc(func(ctx context.Context, run func(context.Context)) {
		dispatchedErr = ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfgs := []types.ExtensionConfig{{ID: "logger", Phase: types.PhasePostResume}}

	if err := tm.fire(ctx, types.PhasePostResume, store.TaskRecord{}, nil, cfgs); err != nil {
		t.Fatalf("fire: %v", err)
	}
	if dispatchedErr != nil {
		t.Errorf("dispatched context err = %v, want nil", dispatchedErr)
	}
}

// modeExtensions are the recording extensions of the user_input_with_modes template, one for each
// phase and mode.
type modeExtensions struct {
	validator *recordingExtension // PRE_RESUME, SYNC
	preAsync  *recordingExtension // PRE_RESUME, ASYNC
	postSync  *recordingExtension // POST_RESUME, SYNC
	logger    *recordingExtension // POST_RESUME, ASYNC (the default)
}

// modesFixture is dispatchFixture on user_input_with_modes, with every extension registered, behind
// a Dispatcher that queues runs instead of running them. What has run when the call returns is
// what ran SYNC; drain then runs what was handed to the Dispatcher.
func modesFixture(t *testing.T) (*TaskManager, *safeMockTaskStore, modeExtensions, *[]func()) {
	t.Helper()
	tm, db, validator, logger, _ := dispatchFixture(t, "user_input_with_modes")
	exts := modeExtensions{validator: validator, preAsync: &recordingExtension{}, postSync: &recordingExtension{}, logger: logger}
	for id, ext := range map[string]*recordingExtension{"pre-async": exts.preAsync, "post-sync": exts.postSync} {
		if err := tm.extensionsRegistry.Register(id, ext); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	queued := new([]func())
	tm.dispatcher = DispatcherFunc(func(ctx context.Context, run func(context.Context)) {
		*queued = append(*queued, func() { run(ctx) })
	})
	return tm, db, exts, queued
}

// drain runs, in order, every run queued by modesFixture's Dispatcher.
func drain(queued *[]func()) {
	for _, run := range *queued {
		run()
	}
	*queued = nil
}

// wantRuns fails t unless each extension has run the given number of times.
func wantRuns(t *testing.T, when string, want map[string]int, got map[string]*recordingExtension) {
	t.Helper()
	for name, n := range want {
		if runs := len(got[name].runs); runs != n {
			t.Errorf("%s: %s ran %d times, want %d", when, name, runs, n)
		}
	}
}

func (e modeExtensions) byName() map[string]*recordingExtension {
	return map[string]*recordingExtension{"validator": e.validator, "pre-async": e.preAsync, "post-sync": e.postSync, "logger": e.logger}
}

// The template's mode, not the phase, decides what the call waits for: the SYNC extensions of both
// phases have run when CompleteTaskStep returns, and the ASYNC ones of both have only been queued.
func TestCompleteTaskStep_ModeDecidesWhatIsAwaited(t *testing.T) {
	tm, _, exts, queued := modesFixture(t)

	if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"age": 20.0}); err != nil {
		t.Fatalf("CompleteTaskStep: %v", err)
	}
	wantRuns(t, "on return", map[string]int{"validator": 1, "post-sync": 1, "pre-async": 0, "logger": 0}, exts.byName())
	if len(*queued) != 2 {
		t.Fatalf("queued dispatches = %d, want 2 (one per phase)", len(*queued))
	}

	drain(queued)
	wantRuns(t, "after the Dispatcher ran", map[string]int{"pre-async": 1, "logger": 1}, exts.byName())

	// An overridden mode does not change the phase an extension is told it runs in.
	if got := exts.preAsync.runs[0].inv.Phase; got != types.PhasePreResume {
		t.Errorf("pre-async phase = %s, want %s", got, types.PhasePreResume)
	}
	if got := exts.postSync.runs[0].inv.Phase; got != types.PhasePostResume {
		t.Errorf("post-sync phase = %s, want %s", got, types.PhasePostResume)
	}
}

// Only a SYNC extension in a phase that runs before the commit can refuse the call. A PRE_RESUME
// ASYNC one and a POST_RESUME SYNC one that fail, or are not registered, only log.
func TestCompleteTaskStep_OverriddenModesCannotRefuse(t *testing.T) {
	t.Run("failing", func(t *testing.T) {
		tm, db, exts, queued := modesFixture(t)
		exts.preAsync.err = errors.New("pre-async failed")
		exts.postSync.err = errors.New("post-sync failed")

		if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"age": 20.0}); err != nil {
			t.Fatalf("CompleteTaskStep = %v, want nil", err)
		}
		drain(queued)
		wantRuns(t, "after the Dispatcher ran", map[string]int{"pre-async": 1, "post-sync": 1, "logger": 1}, exts.byName())
		if state := wakeRow(t, db).State; state != store.StateAdvancing {
			t.Errorf("row state = %s, want %s", state, store.StateAdvancing)
		}
	})

	t.Run("not registered", func(t *testing.T) {
		// dispatchFixture registers only validator and logger, and dispatches inline.
		tm, _, validator, logger, _ := dispatchFixture(t, "user_input_with_modes")

		if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"age": 20.0}); err != nil {
			t.Fatalf("CompleteTaskStep = %v, want nil", err)
		}
		if len(validator.runs) != 1 || len(logger.runs) != 1 {
			t.Errorf("validator runs = %d, logger runs = %d; want 1 each", len(validator.runs), len(logger.runs))
		}
	})
}

// SYNC runs before ASYNC: a refused call announces nothing, in its own phase or the next.
func TestCompleteTaskStep_RefusingSyncDispatchesNothing(t *testing.T) {
	tm, db, exts, queued := modesFixture(t)
	exts.validator.err = errors.New("refused")
	before := wakeRow(t, db)

	if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"age": 20.0}); err == nil {
		t.Fatal("CompleteTaskStep succeeded, want the validator's refusal")
	}
	if len(*queued) != 0 {
		t.Errorf("queued dispatches = %d, want 0", len(*queued))
	}
	wantRuns(t, "after a refusal", map[string]int{"pre-async": 0, "post-sync": 0, "logger": 0}, exts.byName())
	if !reflect.DeepEqual(wakeRow(t, db), before) {
		t.Error("a refused step changed the row")
	}
}

// Each group gets its own copies: what a SYNC extension does to its record never reaches the ASYNC
// ones of the same phase. recordingExtension marks the record it is given as "mutated".
func TestFire_GroupsGetSeparateCopies(t *testing.T) {
	tm, _, exts, queued := modesFixture(t)

	if err := tm.CompleteTaskStep(context.Background(), wakeTaskID, stepA, map[string]any{"age": 20.0}); err != nil {
		t.Fatalf("CompleteTaskStep: %v", err)
	}
	drain(queued)

	for name, ext := range map[string]*recordingExtension{"pre-async": exts.preAsync, "logger": exts.logger} {
		if len(ext.runs) != 1 {
			t.Fatalf("%s runs = %d, want 1", name, len(ext.runs))
		}
		if _, mutated := ext.runs[0].record.Data["mutated"]; mutated {
			t.Errorf("%s saw the SYNC extension's mutation of its record", name)
		}
	}
}

// A draft save runs PRE_RESUME, so it dispatches a PRE_RESUME ASYNC extension too, and never runs
// POST_RESUME ones of either mode.
func TestSaveDraft_DispatchesAsyncPreResume(t *testing.T) {
	tm, _, exts, queued := modesFixture(t)

	if err := tm.SaveDraft(context.Background(), wakeTaskID, stepA, map[string]any{"x": 1}); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	if len(*queued) != 1 {
		t.Fatalf("queued dispatches = %d, want 1", len(*queued))
	}
	drain(queued)
	wantRuns(t, "after a draft save", map[string]int{"validator": 1, "pre-async": 1, "post-sync": 0, "logger": 0}, exts.byName())
}

// A mode that is neither SYNC nor ASYNC (template load rejects it, but a template built in code skips
// load) runs SYNC even where the default is ASYNC, and counts as SYNC for required extensions: the
// run and the check agree, and an unknown mode never stops a guard from guarding.
func TestPhaseSpec_UnknownModeRunsSync(t *testing.T) {
	cfgs := []types.ExtensionConfig{{ID: "x", Phase: types.PhasePostResume, Mode: "BACKGROUND"}}

	syncCfgs, asyncCfgs := phaseSpecs[types.PhasePostResume].split(types.PhasePostResume, cfgs)
	if len(syncCfgs) != 1 || len(asyncCfgs) != 0 {
		t.Errorf("split = %d SYNC, %d ASYNC; want 1, 0", len(syncCfgs), len(asyncCfgs))
	}
	if !declaresSync(cfgs, "x", types.PhasePostResume) {
		t.Error("declaresSync = false, want true: it must agree with split")
	}
}

// phaseSpecs (how a phase runs) and types' phase scopes (which template declares it) are two
// tables in two packages. A phase in only one of them would either load but never run, or run but
// never load, so they must list the same phases.
func TestPhaseSpecs_MatchTypes(t *testing.T) {
	declared := make(map[types.ExecutionPhase]bool)
	for _, phase := range types.Phases() {
		declared[phase] = true
		if _, ok := phaseSpecs[phase]; !ok {
			t.Errorf("phase %s can be declared in a template but has no phaseSpec, so fire refuses it", phase)
		}
	}
	for phase := range phaseSpecs {
		if !declared[phase] {
			t.Errorf("phase %s has a phaseSpec but no scope in types, so no template can declare it", phase)
		}
	}
}

// A phase that runs after its change cannot refuse the call, whatever the mode, so even a failing
// SYNC extension in one only logs. The task phases are such phases.
func TestFire_TaskPhasesCannotRefuse(t *testing.T) {
	for _, phase := range []types.ExecutionPhase{types.PhaseTaskStarted, types.PhaseTaskCompleted} {
		t.Run(string(phase), func(t *testing.T) {
			tm, _, _, _, dispatches := dispatchFixture(t, "generic_user_input")
			failing := &recordingExtension{err: errors.New("failed")}
			if err := tm.extensionsRegistry.Register("failing", failing); err != nil {
				t.Fatal(err)
			}
			cfgs := []types.ExtensionConfig{
				{ID: "failing", Phase: phase, Mode: types.ModeSync},
				{ID: "unregistered", Phase: phase, Mode: types.ModeSync},
				{ID: "failing", Phase: phase}, // the default: ASYNC
			}

			if err := tm.fire(context.Background(), phase, store.TaskRecord{}, nil, cfgs); err != nil {
				t.Fatalf("fire = %v, want nil: %s cannot refuse", err, phase)
			}
			if len(failing.runs) != 2 || *dispatches != 1 {
				t.Errorf("failing runs = %d, dispatches = %d; want 2 runs (SYNC, then the ASYNC default) and 1 dispatch", len(failing.runs), *dispatches)
			}
			if got := failing.runs[0].inv.Phase; got != phase {
				t.Errorf("invocation phase = %s, want %s", got, phase)
			}
		})
	}
}
