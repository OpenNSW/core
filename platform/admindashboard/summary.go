// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package admindashboard serves the admin dashboard's KPI tiles: what was created today, what
// is still open, and what finished today. What counts as a unit of work is the host's choice,
// made by the Counter it passes to NewHandler; TaskCounter counts an agency's own tasks.
package admindashboard

import (
	"context"
	"time"
)

// ModeAgency is the Summary.Mode of a TaskCounter.
const ModeAgency = "agency"

// Summary is the admin dashboard's KPI tiles. Every count is a plain read: nothing here is
// written or cached.
type Summary struct {
	// Mode names what was counted, so a client can word the tiles without asking again.
	Mode         string       `json:"mode"`
	CreatedToday CreatedToday `json:"createdToday"`
	InProgress   InProgress   `json:"inProgress"`
}

// CreatedToday counts the work started since the start of the caller's day. ByFlow splits
// Count by flow when the counter knows the flows; otherwise it is empty, never nil.
type CreatedToday struct {
	Count  int64            `json:"count"`
	ByFlow map[string]int64 `json:"byFlow"`
}

// InProgress counts the work still open (Count), the work finished since the start of the
// caller's day (FinishedToday), and the open work waiting on a user (AwaitingUser; 0 when the
// counter does not track it).
type InProgress struct {
	Count         int64 `json:"count"`
	FinishedToday int64 `json:"finishedToday"`
	AwaitingUser  int64 `json:"awaitingUser"`
}

// Counter builds a Summary. since is the start of "today" in the caller's time zone (their
// local midnight), so the server needs none of its own.
type Counter interface {
	Summary(ctx context.Context, since time.Time) (*Summary, error)
}

// newSummary returns a Summary of mode with every count zero and ByFlow empty.
func newSummary(mode string) *Summary {
	return &Summary{Mode: mode, CreatedToday: CreatedToday{ByFlow: map[string]int64{}}}
}
