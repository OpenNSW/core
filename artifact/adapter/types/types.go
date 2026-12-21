// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package types

import (
	"encoding/json"
	"fmt"
)

// TaskTemplate describes a Task — the macro unit of work activated by a parent
// workflow. A Task runs a child workflow whose nodes invoke StepTemplates.
type TaskTemplate struct {
	ID             string `json:"id"`
	Type           string `json:"type"`             // user-facing category (e.g. "APPLICATION")
	WorkflowID     string `json:"workflow_id"`      // points at a registered engine.WorkflowDefinition
	RenderConfigID string `json:"render_config_id"` // task-level render config
	// Claimable says whether the task can be claimed (see store.TaskRecord.ClaimedBy). False, the
	// default, gives it no claims. Taskflow does not enforce it: the host offers claims, and calls
	// TaskManager.ClaimTask, only for a claimable task.
	Claimable bool `json:"claimable"`
	// Read lists who may read the task. Taskflow does not enforce it: the host decides which
	// roles a caller holds.
	Read ReadPolicy `json:"read"`
	// Extensions run at the task's own lifecycle points (the phases whose scope is ScopeTask, such
	// as TASK_STARTED and TASK_COMPLETED), each in its mode.
	Extensions []ExtensionConfig `json:"extensions,omitempty"`
}

// ReadPolicy lists the roles that may read a task, in precedence order: a caller holding
// several reads it as the first one listed. Roles are opaque to taskflow. An empty list leaves
// the decision to the host.
type ReadPolicy struct {
	Roles []string `json:"roles"`
}

// ExecutionPhase identifies a point in a task's lifecycle at which an extension may be invoked.
// Each phase is declared on one kind of template (see PhaseScope).
type ExecutionPhase string

const (
	// PhasePreResume runs before a step's submission is accepted, in CompleteTaskStep, and in
	// SaveDraft with the step's draft command as the command.
	PhasePreResume ExecutionPhase = "PRE_RESUME"
	// PhasePostResume runs after a step's submission is accepted, in CompleteTaskStep only.
	PhasePostResume ExecutionPhase = "POST_RESUME"
	// PhaseTaskStarted runs once the task's row exists and its workflow has started, in StartTask.
	PhaseTaskStarted ExecutionPhase = "TASK_STARTED"
	// PhaseTaskCompleted runs once the task's row is marked completed, in HandleTaskCompletion,
	// before the parent workflow is woken.
	PhaseTaskCompleted ExecutionPhase = "TASK_COMPLETED"
)

// PhaseScope is the kind of template that may declare a phase.
type PhaseScope int

const (
	// ScopeStep phases are declared on a step template.
	ScopeStep PhaseScope = iota + 1
	// ScopeTask phases are declared on a task template.
	ScopeTask
)

func (s PhaseScope) String() string {
	switch s {
	case ScopeStep:
		return "step"
	case ScopeTask:
		return "task"
	default:
		return "unknown"
	}
}

// phaseScopes lists every known phase. A new phase is added here, where the templates declare it,
// and to the orchestrator's phaseSpecs, where it says how the phase runs; a test there checks that
// the two list the same phases.
var phaseScopes = map[ExecutionPhase]PhaseScope{
	PhasePreResume:     ScopeStep,
	PhasePostResume:    ScopeStep,
	PhaseTaskStarted:   ScopeTask,
	PhaseTaskCompleted: ScopeTask,
}

// Scope returns the kind of template that may declare p, and false for an unknown phase.
func (p ExecutionPhase) Scope() (PhaseScope, bool) {
	s, ok := phaseScopes[p]
	return s, ok
}

// Phases returns every known phase, in no particular order.
func Phases() []ExecutionPhase {
	phases := make([]ExecutionPhase, 0, len(phaseScopes))
	for p := range phaseScopes {
		phases = append(phases, p)
	}
	return phases
}

// ExecutionMode is how an extension runs within its phase. It is chosen by whoever writes the
// template, not by the extension. Empty means the phase's default, which the orchestrator sets
// per phase: SYNC for PRE_RESUME, ASYNC for POST_RESUME and the task phases.
type ExecutionMode string

const (
	// ModeSync runs the extension inline: the call that fired the phase waits for it.
	ModeSync ExecutionMode = "SYNC"
	// ModeAsync hands the extension to the orchestrator's Dispatcher: the call does not wait.
	ModeAsync ExecutionMode = "ASYNC"
)

// Valid reports whether m is empty (the phase's default) or a known mode. Modes are matched
// exactly, in upper case, as phases are.
func (m ExecutionMode) Valid() bool {
	return m == "" || m == ModeSync || m == ModeAsync
}

// ValidateExtensions checks the extensions a template of the given scope declares: every phase must
// be known and declared at that scope, and every mode must be valid. Template loaders call it so a
// typo fails the deployment, not a call: an extension in an unknown phase would otherwise never
// run, which for an authorization extension leaves the step unguarded.
func ValidateExtensions(exts []ExtensionConfig, scope PhaseScope) error {
	for _, ext := range exts {
		phaseScope, known := ext.Phase.Scope()
		if !known {
			return fmt.Errorf("extension %q: unknown phase %q", ext.ID, ext.Phase)
		}
		if phaseScope != scope {
			return fmt.Errorf("extension %q: phase %s belongs on a %s template, not a %s template", ext.ID, ext.Phase, phaseScope, scope)
		}
		if !ext.Mode.Valid() {
			return fmt.Errorf("extension %q: unknown mode %q (want %q or %q)", ext.ID, ext.Mode, ModeSync, ModeAsync)
		}
	}
	return nil
}

// ExtensionConfig defines configuration for an extension attached to a task or step template.
type ExtensionConfig struct {
	ID    string         `json:"id"`
	Phase ExecutionPhase `json:"phase"`
	// Mode overrides the phase's default mode; leave it empty to keep the default.
	Mode       ExecutionMode   `json:"mode,omitempty"`
	Properties json.RawMessage `json:"properties,omitempty"`
}

// StepTemplate describes a Step — one execution inside a Task's workflow
// that delegates to a plugin.
type StepTemplate struct {
	ID string `json:"id"`
	// PluginType is the plugin routing key (e.g. "USER_INPUT"), unrelated to TaskTemplate.Type
	// (the Task's own business category) despite the historical JSON key they share. Written
	// "task_type" in template JSON for compatibility with existing definitions.
	//
	// TODO(#taskflow-guarded-writes): change the wire key to "plugin_type" (and migrate every
	// stored StepTemplate, in this repo and in hosts) once that content migration is planned.
	PluginType       string            `json:"task_type"`
	PluginProperties json.RawMessage   `json:"plugin_properties"`          // plugin-specific config
	OutputNamespace  string            `json:"output_namespace,omitempty"` // top-level slot in TaskRecord.Data where CompleteTaskStep payloads are written
	Extensions       []ExtensionConfig `json:"extensions,omitempty"`       // extensions CompleteTaskStep and SaveDraft run, each in its phase and mode
	// Draft, when set, lets SaveDraft store partial input for the step under OutputNamespace
	// without completing it. A step without it does not accept drafts.
	Draft *DraftConfig `json:"draft,omitempty"`
}

// DraftConfig turns on draft saving for a step.
type DraftConfig struct {
	// Command is the command a draft save is authorized as: the PRE_RESUME extensions see it as
	// the payload's "__command", so an authz rule names it like any other command of the step.
	Command string `json:"command"`
}
