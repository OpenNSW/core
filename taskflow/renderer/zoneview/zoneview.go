// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package zoneview

import (
	"encoding/json"
	"time"
)

// Action is the state-level operational record: in this state, this command
// is legal. Command is the sole identifier; dispatch behavior (whether to
// gather form data, validation gating, etc.) is decided by the claiming
// section's renderer based on its element catalog — not by the action.
type Action struct {
	Command string `json:"command"`
}

// HandleClaim is one section-side binding of a command to a renderer-defined
// screen element. Command joins this claim to a state-level Action; Label is
// the user-facing text; Element is a free-form identifier owned by the
// section's renderer (e.g. "primary_action", "secondary_action" for a FORM
// projector) — the data layer does not interpret it.
//
// "Claim" here means a section laying claim to a command. It is unrelated to
// the authorization claims in renderer.Facts.Claims, which decide whether a
// section is rendered at all.
//
// PreConfirm optionally configures the dialog that asks the user before the
// handle is sent; the data layer carries it without interpreting it.
type HandleClaim struct {
	Command    string            `json:"command"`
	Label      string            `json:"label"`
	Element    string            `json:"element,omitempty"`
	PreConfirm *HandlePreConfirm `json:"pre_confirm,omitempty"`
}

// HandlePreConfirm configures the dialog that asks the user to confirm a
// handle before it is sent. Skip sends the handle without asking; an empty
// Title or Description leaves the renderer's own text.
type HandlePreConfirm struct {
	Skip        bool   `json:"skip,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// SectionView is the per-zone trader-app metadata read from render.json
// alongside uiprojector's Blueprint. Handles enumerates the commands the
// section claims; role is derived from those during merge (interactive iff
// any claimed handle is legal in the current state). uiprojector ignores
// this field entirely.
type SectionView struct {
	Handles []HandleClaim `json:"handles,omitempty"`
}

// LayoutRef points a state at one of the render config's named layouts. Ref is
// a JSON pointer of the form "#/layouts/<name>".
type LayoutRef struct {
	Ref string `json:"$ref"`
}

// StateView declares what affordances a task offers while it sits in a given
// state. Empty (or missing) means the state is terminal / non-interactive.
// Order selects the layout that fixes the render order of the sections
// visible in this state; without it, sections are ordered by their key.
type StateView struct {
	Actions []Action   `json:"actions,omitempty"`
	Order   *LayoutRef `json:"order,omitempty"`
}

// TaskTemplateConfig is the trader-app-level view of a render.json blob. The
// projector fields (templateId, dataKey, visibleWhen, …) are decoded by
// uiprojector and not modeled here. Only Sections (handles), Layouts and
// States (lifecycle action list + layout reference) are consumed here.
//
// Each layout is a permutation of all section keys and expresses relative
// order only, never visibility: visibility stays with each section's
// visibleWhen. Several states may share one layout when they agree on the
// relative order of the sections they show.
type TaskTemplateConfig struct {
	Sections map[string]SectionView `json:"sections,omitempty"`
	Layouts  map[string][]string    `json:"layouts,omitempty"`
	States   map[string]StateView   `json:"states,omitempty"`
}

// EnrichedComponent is one entry of the rendered view: projector output
// (Title, Type, Payload) merged with the section's handles legal in the
// current state. ID is the section's key in the render config. There is no separate
// role/interactivity label: a zone is interactive iff Handles is non-empty,
// which is the only fact any consumer needs to decide editability and footer
// visibility.
type EnrichedComponent struct {
	ID      string          `json:"id"`
	Title   string          `json:"title,omitempty"`
	Type    string          `json:"type"`
	Handles []HandleClaim   `json:"handles,omitempty"`
	Payload json.RawMessage `json:"payload"`
}

// ZoneView is the wire shape the trader-app's zone renderer consumes (see
// portals/apps/trader-app/src/zones/types.ts). View is the ordered list of
// EnrichedComponent emitted by TaskRenderer; no separate top-level actions
// list — actions ship inside their claiming zone's handles.
type ZoneView struct {
	TaskID   string `json:"task_id"`
	TaskType string `json:"task_type"`
	State    string `json:"state"`
	// StepID is the step the task is on; actions taken on this view must send it back. Version
	// increases every time the task moves on; it is read-only and never accepted as input.
	StepID  string `json:"step_id,omitempty"`
	Version int64  `json:"version"`
	// ClaimedBy is who holds the task's claim, as the host recorded it; empty when the task is
	// unclaimed. ClaimedAt is when they claimed it. The view is the same whoever holds the claim:
	// to show or hide sections by it, the host passes a claim fact to Assemble.
	ClaimedBy string          `json:"claimed_by,omitempty"`
	ClaimedAt *time.Time      `json:"claimed_at,omitempty"`
	View      json.RawMessage `json:"view"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}
