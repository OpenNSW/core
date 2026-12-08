// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package admindashboard

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var since = time.Date(2026, 12, 3, 0, 0, 0, 0, time.FixedZone("+0530", 5*3600+1800))

func newMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

var countColumns = []string{"created", "completed", "open", "awaiting_user"}

func TestTaskCounter_CountsTheAgencysOwnTasks(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`FROM taskflow_tasks t WHERE COALESCE\(t\.task_type, ''\) <> 'SYSTEM'`+
		` AND EXISTS \(SELECT 1 FROM taskflow_task_roles r WHERE r\.task_id = t\.task_id AND r\.role IN \(\$3,\$4\)\)`).
		WithArgs(since, since, "inspector", "officer").
		WillReturnRows(sqlmock.NewRows(countColumns).AddRow(4, 2, 7, 3))

	got, err := NewTaskCounter(db, []string{"inspector", "officer"}).Summary(context.Background(), since)

	require.NoError(t, err)
	assert.Equal(t, &Summary{
		Mode:         ModeAgency,
		CreatedToday: CreatedToday{Count: 4, ByFlow: map[string]int64{}},
		InProgress:   InProgress{Count: 7, FinishedToday: 2, AwaitingUser: 3},
	}, got)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A SYSTEM task carries read roles like any other, but no officer sees it in their task lists,
// so the counts must leave it out even when an agency read role may read it.
func TestTaskCounter_LeavesOutSystemTasks(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`WHERE COALESCE\(t\.task_type, ''\) <> 'SYSTEM' AND EXISTS`).
		WithArgs(since, since, "officer").
		WillReturnRows(sqlmock.NewRows(countColumns).AddRow(0, 0, 0, 0))

	_, err := NewTaskCounter(db, []string{"officer"}).Summary(context.Background(), since)

	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet(), "the query must exclude SYSTEM tasks")
}

func TestTaskCounter_AwaitingUserCountsOnlyPendingUser(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`, count\(\*\) FILTER \(WHERE t\.state = 'PENDING_USER'\) FROM taskflow_tasks t`).
		WithArgs(since, since, "officer").
		WillReturnRows(sqlmock.NewRows(countColumns).AddRow(0, 0, 0, 0))

	_, err := NewTaskCounter(db, []string{"officer"}).Summary(context.Background(), since)

	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet(), "a task waiting on a payment is not waiting on the officer")
}

func TestTaskCounter_NoOwnRolesCountsNothing(t *testing.T) {
	for name, roles := range map[string][]string{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)

			got, err := NewTaskCounter(db, roles).Summary(context.Background(), since)

			require.NoError(t, err)
			assert.Equal(t, &Summary{Mode: ModeAgency, CreatedToday: CreatedToday{ByFlow: map[string]int64{}}}, got)
			assert.NoError(t, mock.ExpectationsWereMet(), "no query may run without roles")
		})
	}
}

func TestTaskCounter_ReturnsTheDatabaseError(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`FROM taskflow_tasks`).WillReturnError(errors.New("connection reset"))

	_, err := NewTaskCounter(db, []string{"officer"}).Summary(context.Background(), since)

	assert.ErrorContains(t, err, "connection reset")
}
