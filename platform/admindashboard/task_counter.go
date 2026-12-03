// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package admindashboard

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// TaskCounter counts an agency's own tasks: those one of its roles may read. It counts what
// the agency's task lists show, so SYSTEM tasks, which no officer sees, are left out.
type TaskCounter struct {
	db       *sql.DB
	ownRoles []string
}

// NewTaskCounter creates a TaskCounter on the app's shared *sql.DB. ownRoles are the roles
// whose tasks are the agency's own; with none, every count is zero.
func NewTaskCounter(db *sql.DB, ownRoles []string) *TaskCounter {
	return &TaskCounter{db: db, ownRoles: ownRoles}
}

// Summary counts the agency's tasks created since since, still open, completed since since,
// and waiting on its officer (PENDING_USER or PENDING_PAYMENT).
func (c *TaskCounter) Summary(ctx context.Context, since time.Time) (*Summary, error) {
	out := newSummary(ModeAgency)
	if len(c.ownRoles) == 0 {
		return out, nil
	}

	args := make([]any, 0, 2+len(c.ownRoles))
	args = append(args, since, since)
	roles := make([]string, len(c.ownRoles))
	for i, role := range c.ownRoles {
		args = append(args, role)
		roles[i] = fmt.Sprintf("$%d", len(args))
	}
	// #nosec G202 -- roles holds only numbered placeholders; every value is bound.
	query := `SELECT count(*) FILTER (WHERE t.created_at >= $1),` +
		` count(*) FILTER (WHERE t.state = 'COMPLETED' AND t.updated_at >= $2),` +
		` count(*) FILTER (WHERE COALESCE(t.state, '') NOT IN ('COMPLETED', 'CANCELLED')),` +
		` count(*) FILTER (WHERE t.state IN ('PENDING_USER', 'PENDING_PAYMENT'))` +
		` FROM taskflow_tasks t` +
		` WHERE COALESCE(t.task_type, '') <> 'SYSTEM'` +
		` AND EXISTS (SELECT 1 FROM taskflow_task_roles r WHERE r.task_id = t.task_id AND r.role IN (` + strings.Join(roles, ",") + `))`

	var created, completed, open, awaitingUser int64
	if err := c.db.QueryRowContext(ctx, query, args...).Scan(&created, &completed, &open, &awaitingUser); err != nil {
		return nil, fmt.Errorf("count agency tasks: %w", err)
	}
	out.CreatedToday.Count = created
	out.InProgress = InProgress{Count: open, FinishedToday: completed, AwaitingUser: awaitingUser}
	return out, nil
}
