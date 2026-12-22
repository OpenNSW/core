// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package orchestrator

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"go.temporal.io/sdk/activity"

	"github.com/OpenNSW/core/artifact/adapter/types"
	"github.com/OpenNSW/core/taskflow/extensions"
	"github.com/OpenNSW/core/taskflow/store"
	engine "github.com/OpenNSW/core/workflow"
)

// taskPhaseExtensions are the recording extensions test_template_with_extensions declares.
type taskPhaseExtensions map[string]*recordingExtension

// taskPhasesFixture is a TaskManager over an empty store, with every extension of
// test_template_with_extensions registered as a recordingExtension, wf as its workflow manager,
// and a Dispatcher that queues runs (drain them with drain). What has run when a call returns is
// what ran SYNC.
func taskPhasesFixture(t *testing.T, wf *mockTemporalManager) (*TaskManager, *safeMockTaskStore, taskPhaseExtensions, *[]func()) {
	t.Helper()
	exts := taskPhaseExtensions{}
	extReg := extensions.NewRegistry()
	for _, id := range []string{"started-sync", "started-async", "completed-sync", "completed-async"} {
		exts[id] = &recordingExtension{}
		if err := extReg.Register(id, exts[id]); err != nil {
			t.Fatal(err)
		}
	}
	queued := new([]func())
	queue := DispatcherFunc(func(ctx context.Context, run func(context.Context)) {
		*queued = append(*queued, func() { run(ctx) })
	})
	db := newSafeMockTaskStore()
	tm := NewTaskManager(db, newTestRegistry(), newTestPluginsRegistry(), extReg, wf, noopCallback, noopRenderer{}, WithDispatcher(queue))
	return tm, db, exts, queued
}

// startPayload starts task "task-1" from test_template_with_extensions.
func startPayload() engine.TaskPayload {
	return engine.TaskPayload{
		ManifestVersion: 1,
		WorkflowID:      "parent-wf",
		ActivationID:    "task-1",
		TaskTemplateID:  "test_template_with_extensions",
		Inputs:          map[string]any{"consignment": map[string]any{"id": "C-1"}},
	}
}

func (e taskPhaseExtensions) runs(id string) int { return len(e[id].runs) }

// TASK_STARTED fires once the task's workflow has started: the SYNC extension before StartTask
// returns, the ASYNC one through the Dispatcher. Both get the new task's record and the task's
// inputs as the payload. No TASK_COMPLETED extension runs.
func TestStartTask_FiresTaskStarted(t *testing.T) {
	tm, _, exts, queued := taskPhasesFixture(t, &mockTemporalManager{})

	if _, err := tm.StartTask(context.Background(), startPayload()); !errors.Is(err, activity.ErrResultPending) {
		t.Fatalf("StartTask = %v, want ErrResultPending", err)
	}
	if exts.runs("started-sync") != 1 || exts.runs("started-async") != 0 || len(*queued) != 1 {
		t.Fatalf("on return: started-sync runs = %d, started-async runs = %d, queued = %d; want 1, 0, 1",
			exts.runs("started-sync"), exts.runs("started-async"), len(*queued))
	}
	drain(queued)

	for _, id := range []string{"started-sync", "started-async"} {
		if exts.runs(id) != 1 {
			t.Fatalf("%s runs = %d, want 1", id, exts.runs(id))
		}
		got := exts[id].runs[0]
		if !got.hasInv || got.inv.Phase != types.PhaseTaskStarted {
			t.Errorf("%s invocation = %+v (present %v), want phase %s", id, got.inv, got.hasInv, types.PhaseTaskStarted)
		}
		if got.record.TaskID != "task-1" || got.record.State != "STARTING" {
			t.Errorf("%s record = task %q in %q, want task-1 in STARTING", id, got.record.TaskID, got.record.State)
		}
		if want := startPayload().Inputs; !reflect.DeepEqual(got.payload, want) {
			t.Errorf("%s payload = %v, want the task's inputs %v", id, got.payload, want)
		}
	}
	for _, id := range []string{"completed-sync", "completed-async"} {
		if exts.runs(id) != 0 {
			t.Errorf("%s ran on start", id)
		}
	}
}

// A task whose workflow failed to start has not started, so nothing fires; the error still
// reaches Temporal, which retries StartTask.
func TestStartTask_WorkflowStartFailureFiresNothing(t *testing.T) {
	wf := &mockTemporalManager{startWorkflowFunc: func(context.Context, string, engine.WorkflowDefinition, map[string]any) error {
		return errors.New("temporal unavailable")
	}}
	tm, _, exts, queued := taskPhasesFixture(t, wf)

	if _, err := tm.StartTask(context.Background(), startPayload()); err == nil || errors.Is(err, activity.ErrResultPending) {
		t.Fatalf("StartTask = %v, want the workflow start error", err)
	}
	if exts.runs("started-sync") != 0 || len(*queued) != 0 {
		t.Errorf("started-sync runs = %d, queued = %d; want 0, 0", exts.runs("started-sync"), len(*queued))
	}
}

// TASK_STARTED cannot refuse: a failing SYNC extension is logged, the task still starts, and the
// ASYNC one is still dispatched.
func TestStartTask_FailingTaskStartedExtensionDoesNotFailTheStart(t *testing.T) {
	tm, db, exts, queued := taskPhasesFixture(t, &mockTemporalManager{})
	exts["started-sync"].err = errors.New("audit store down")

	if _, err := tm.StartTask(context.Background(), startPayload()); !errors.Is(err, activity.ErrResultPending) {
		t.Fatalf("StartTask = %v, want ErrResultPending", err)
	}
	if _, err := db.GetTask(context.Background(), "task-1"); err != nil {
		t.Errorf("task row missing: %v", err)
	}
	drain(queued)
	if exts.runs("started-async") != 1 {
		t.Errorf("started-async runs = %d, want 1", exts.runs("started-async"))
	}
}

// A task template without extensions starts exactly as before: nothing runs or is dispatched.
func TestStartTask_TemplateWithoutExtensionsFiresNothing(t *testing.T) {
	tm, _, exts, queued := taskPhasesFixture(t, &mockTemporalManager{})
	payload := startPayload()
	payload.TaskTemplateID = "test_template"

	if _, err := tm.StartTask(context.Background(), payload); !errors.Is(err, activity.ErrResultPending) {
		t.Fatalf("StartTask = %v, want ErrResultPending", err)
	}
	if len(*queued) != 0 {
		t.Errorf("queued = %d, want 0", len(*queued))
	}
	for id := range exts {
		if exts.runs(id) != 0 {
			t.Errorf("%s ran for a template that declares no extensions", id)
		}
	}
}

// completingFixture is taskPhasesFixture with completionFixture's task (its last step, seq 6,
// submitted) on task template templateID. onCompleted is the parent wake-up; it gets the
// extensions so it can check what ran before it.
func completingFixture(t *testing.T, templateID string, onCompleted func(taskPhaseExtensions) error) (*TaskManager, *safeMockTaskStore, taskPhaseExtensions, *[]func()) {
	t.Helper()
	tm, db, exts, queued := taskPhasesFixture(t, &mockTemporalManager{})
	db.InitTask(context.Background(), store.TaskRecord{
		ManifestVersion: 1, TaskTemplateID: templateID,
		TaskID: wakeTaskID, TaskWorkflowID: "task-wf", State: "STARTING", Data: map[string]any{"in": "value"},
		ParentWorkflowID: "parent-wf", ParentStepID: "parent-step",
	})
	if _, err := db.ClaimStep(context.Background(), wakeTaskID, store.StepClaim{StepID: stepB, Seq: 6, State: store.StateStartingStep}); err != nil {
		t.Fatal(err)
	}
	tm.onTaskCompleted = func(string, string, map[string]any) error { return onCompleted(exts) }
	return tm, db, exts, queued
}

// TASK_COMPLETED fires once the row is marked completed, before the parent is woken: the SYNC
// extension has finished by then, and the ASYNC one is dispatched. Both get the completed record
// and the workflow's final variables as the payload.
func TestHandleTaskCompletion_FiresTaskCompletedBeforeWakingTheParent(t *testing.T) {
	woken := false
	tm, _, exts, queued := completingFixture(t, "test_template_with_extensions", func(exts taskPhaseExtensions) error {
		woken = true
		if exts.runs("completed-sync") != 1 {
			t.Error("parent woken before the SYNC TASK_COMPLETED extension ran")
		}
		return nil
	})

	if err := tm.HandleTaskCompletion(context.Background(), completion(6)); err != nil {
		t.Fatalf("HandleTaskCompletion: %v", err)
	}
	if !woken || len(*queued) != 1 {
		t.Fatalf("woken = %v, queued = %d; want true, 1", woken, len(*queued))
	}
	drain(queued)

	for _, id := range []string{"completed-sync", "completed-async"} {
		if exts.runs(id) != 1 {
			t.Fatalf("%s runs = %d, want 1", id, exts.runs(id))
		}
		got := exts[id].runs[0]
		if got.inv.Phase != types.PhaseTaskCompleted {
			t.Errorf("%s phase = %s, want %s", id, got.inv.Phase, types.PhaseTaskCompleted)
		}
		if got.record.TaskID != wakeTaskID || got.record.State != store.StateCompleted || got.record.Seq != 6 {
			t.Errorf("%s record = (%q, %q, %d), want (%q, %q, 6)", id, got.record.TaskID, got.record.State, got.record.Seq, wakeTaskID, store.StateCompleted)
		}
		if want := completion(6).FinalVariables; !reflect.DeepEqual(got.payload, want) {
			t.Errorf("%s payload = %v, want the final variables %v", id, got.payload, want)
		}
	}
	for _, id := range []string{"started-sync", "started-async"} {
		if exts.runs(id) != 0 {
			t.Errorf("%s ran on completion", id)
		}
	}
}

// Only a completion that marked the row fires. A cancelled task drops the completion, and a row
// already past it is left alone (the parent is still woken); neither fires anything.
func TestHandleTaskCompletion_UnmarkedCompletionFiresNothing(t *testing.T) {
	t.Run("cancelled task", func(t *testing.T) {
		tm, db, exts, queued := completingFixture(t, "test_template_with_extensions", func(taskPhaseExtensions) error {
			t.Error("parent woken for a cancelled task")
			return nil
		})
		if _, err := db.CancelTask(context.Background(), wakeTaskID); err != nil {
			t.Fatal(err)
		}

		if err := tm.HandleTaskCompletion(context.Background(), completion(6)); err != nil {
			t.Fatalf("HandleTaskCompletion: %v", err)
		}
		if exts.runs("completed-sync") != 0 || len(*queued) != 0 {
			t.Errorf("completed-sync runs = %d, queued = %d; want 0, 0", exts.runs("completed-sync"), len(*queued))
		}
	})

	t.Run("row past the completion", func(t *testing.T) {
		woken := false
		tm, _, exts, queued := completingFixture(t, "test_template_with_extensions", func(taskPhaseExtensions) error {
			woken = true
			return nil
		})

		if err := tm.HandleTaskCompletion(context.Background(), completion(5)); err != nil {
			t.Fatalf("HandleTaskCompletion: %v", err)
		}
		if !woken {
			t.Error("parent not woken")
		}
		if exts.runs("completed-sync") != 0 || len(*queued) != 0 {
			t.Errorf("completed-sync runs = %d, queued = %d; want 0, 0", exts.runs("completed-sync"), len(*queued))
		}
	})
}

// TASK_COMPLETED never holds up the parent: not when an extension fails, and not when the task
// template can't be loaded.
func TestHandleTaskCompletion_TaskCompletedNeverBlocksTheParent(t *testing.T) {
	t.Run("failing extension", func(t *testing.T) {
		woken := false
		tm, _, exts, queued := completingFixture(t, "test_template_with_extensions", func(taskPhaseExtensions) error {
			woken = true
			return nil
		})
		exts["completed-sync"].err = errors.New("audit store down")

		if err := tm.HandleTaskCompletion(context.Background(), completion(6)); err != nil {
			t.Fatalf("HandleTaskCompletion = %v, want nil", err)
		}
		drain(queued)
		if !woken || exts.runs("completed-async") != 1 {
			t.Errorf("woken = %v, completed-async runs = %d; want true, 1", woken, exts.runs("completed-async"))
		}
	})

	t.Run("task template not loaded", func(t *testing.T) {
		woken := false
		tm, db, exts, queued := completingFixture(t, "removed_from_the_manifest", func(taskPhaseExtensions) error {
			woken = true
			return nil
		})

		if err := tm.HandleTaskCompletion(context.Background(), completion(6)); err != nil {
			t.Fatalf("HandleTaskCompletion = %v, want nil", err)
		}
		if !woken || wakeRow(t, db).State != store.StateCompleted {
			t.Errorf("woken = %v, row = %q; want the task completed and the parent woken", woken, wakeRow(t, db).State)
		}
		if exts.runs("completed-sync") != 0 || len(*queued) != 0 {
			t.Errorf("completed-sync runs = %d, queued = %d; want 0, 0", exts.runs("completed-sync"), len(*queued))
		}
	})
}

// HandleTaskCompletion is retried when waking the parent fails, and the retry marks the row again,
// so TASK_COMPLETED fires again: the phase is at-least-once.
func TestHandleTaskCompletion_RetryFiresTaskCompletedAgain(t *testing.T) {
	calls := 0
	tm, _, exts, _ := completingFixture(t, "test_template_with_extensions", func(taskPhaseExtensions) error {
		calls++
		if calls == 1 {
			return errors.New("parent unreachable")
		}
		return nil
	})

	if err := tm.HandleTaskCompletion(context.Background(), completion(6)); err == nil {
		t.Fatal("first attempt succeeded, want the wake-up error")
	}
	if err := tm.HandleTaskCompletion(context.Background(), completion(6)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if exts.runs("completed-sync") != 2 {
		t.Errorf("completed-sync runs = %d, want 2 (once per attempt)", exts.runs("completed-sync"))
	}
}
