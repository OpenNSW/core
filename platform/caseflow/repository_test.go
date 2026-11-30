// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package caseflow

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func newMockRepo(t *testing.T) (Repository, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewRepository(db), mock
}

func TestEnsureCase(t *testing.T) {
	repo, mock := newMockRepo(t)
	mock.ExpectExec(`INSERT INTO cases .* ON CONFLICT \(id\) DO NOTHING`).WithArgs("C1").
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := repo.EnsureCase(context.Background(), "C1"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRecord(t *testing.T) {
	f := Flow{WorkflowID: "C1:export:u1", CaseID: "C1", TemplateID: "export", ManifestVersion: 3, Payload: []byte(`{"a":1}`)}

	t.Run("new flow reopens its case", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WithArgs("C1").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).
			WithArgs("C1:export:u1", "C1", "export", 3, StatusStarting, []byte(`{"a":1}`)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).
			WithArgs(CaseInProgress, "C1").
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()

		if err := repo.Record(context.Background(), f, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("new flow records its owner in each of its roles with it", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO case_parties .* ON CONFLICT \(case_id, role\) DO UPDATE`).
			WithArgs("C1", "reviewer", "ou", "office").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_parties .* ON CONFLICT \(case_id, role\) DO UPDATE`).
			WithArgs("C1", "officer", "ou", "office").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		if err := repo.Record(context.Background(), f, &Owner{OUHandle: "office", Roles: []string{"reviewer", "officer"}}, nil); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	// The first role is in when the second fails, and the rollback takes it with the flow.
	t.Run("a failed owner insert rolls back the flow", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO case_parties`).WithArgs("C1", "reviewer", "ou", "office").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_parties`).WithArgs("C1", "officer", "ou", "office").WillReturnError(sql.ErrConnDone)
		mock.ExpectRollback()

		if err := repo.Record(context.Background(), f, &Owner{OUHandle: "office", Roles: []string{"reviewer", "officer"}}, nil); err == nil {
			t.Fatal("want the insert's error")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("no payload is stored as NULL", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO case_flows`).
			WithArgs("C1:export:u2", "C1", "export", 0, StatusStarting, nil).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()

		if err := repo.Record(context.Background(), Flow{WorkflowID: "C1:export:u2", CaseID: "C1", TemplateID: "export"}, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("repeat workflow ID removes the case it just created", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`DELETE FROM cases`).WithArgs("C1").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		if err := repo.Record(context.Background(), f, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	// The owner and case info were recorded with the flow that won the insert.
	t.Run("repeat workflow ID keeps a case that already existed, and records no owner or case info", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()

		if err := repo.Record(context.Background(), f, &Owner{OUHandle: "office", Roles: []string{"officer"}}, &CaseInfo{Name: "Acme Ltd"}); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a failed insert rolls back", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnError(sql.ErrConnDone)
		mock.ExpectRollback()

		if err := repo.Record(context.Background(), f, nil, nil); err == nil {
			t.Fatal("want the insert's error")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRecordCaseInfo(t *testing.T) {
	f := Flow{WorkflowID: "C1:export:u1", CaseID: "C1", TemplateID: "export", ManifestVersion: 3, Payload: []byte(`{"a":1}`)}

	t.Run("new flow writes its case info with it", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`UPDATE cases\s+SET attributes = attributes \|\| \$1::jsonb, name = COALESCE\(NULLIF\(\$2, ''\), name\)`).
			WithArgs([]byte(`{"applicant":{"name":"Acme Ltd"}}`), "Acme Ltd", "C1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_parties`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		info := &CaseInfo{Attributes: map[string]any{"applicant": map[string]any{"name": "Acme Ltd"}}, Name: "Acme Ltd"}
		if err := repo.Record(context.Background(), f, &Owner{OUHandle: "office", Roles: []string{"officer"}}, info); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	// Merged into an object, null would make an array, so no attributes are sent as {}.
	t.Run("case info without attributes merges an empty object", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`SET attributes`).WithArgs([]byte(`{}`), "Acme Ltd", "C1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		if err := repo.Record(context.Background(), f, nil, &CaseInfo{Name: "Acme Ltd"}); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a failed case info write rolls back the flow", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO cases`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`INSERT INTO case_flows`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`SET attributes`).WillReturnError(sql.ErrConnDone)
		mock.ExpectRollback()

		if err := repo.Record(context.Background(), f, nil, &CaseInfo{Name: "Acme Ltd"}); err == nil {
			t.Fatal("want the write's error")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCaseAttributes(t *testing.T) {
	const q = `SELECT attributes FROM cases WHERE id = \$1`

	t.Run("a case's attributes", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(q).WithArgs("C1").
			WillReturnRows(sqlmock.NewRows([]string{"attributes"}).AddRow([]byte(`{"applicant":{"name":"Acme Ltd"}}`)))

		attrs, err := repo.CaseAttributes(context.Background(), "C1")
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"applicant": map[string]any{"name": "Acme Ltd"}}
		if !reflect.DeepEqual(attrs, want) {
			t.Fatalf("attributes = %v, want %v", attrs, want)
		}
	})

	t.Run("no such case", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(q).WithArgs("C1").WillReturnRows(sqlmock.NewRows([]string{"attributes"}))

		attrs, err := repo.CaseAttributes(context.Background(), "C1")
		if err != nil || attrs != nil {
			t.Fatalf("attributes, err = %v, %v; want none, nil", attrs, err)
		}
	})

	t.Run("a failed read", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(q).WithArgs("C1").WillReturnError(sql.ErrConnDone)

		if _, err := repo.CaseAttributes(context.Background(), "C1"); err == nil {
			t.Fatal("want the read's error")
		}
	})
}

// SharedAttributes returns only the listed keys, so a key nobody listed never leaves.
func TestSharedAttributes(t *testing.T) {
	const q = `SELECT attributes FROM cases WHERE id = \$1`
	keys := []string{"applicant"}

	t.Run("only the listed keys", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(q).WithArgs("C1").
			WillReturnRows(sqlmock.NewRows([]string{"attributes"}).AddRow([]byte(`{"applicant":{"name":"Acme Ltd"},"cmsKey":"secret"}`)))

		attrs, err := SharedAttributes{Repo: repo, Keys: keys}.CaseAttributes(context.Background(), "C1")
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"applicant": map[string]any{"name": "Acme Ltd"}}
		if !reflect.DeepEqual(attrs, want) {
			t.Fatalf("attributes = %v, want %v", attrs, want)
		}
	})

	t.Run("none listed", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(q).WithArgs("C1").
			WillReturnRows(sqlmock.NewRows([]string{"attributes"}).AddRow([]byte(`{"cmsKey":"secret"}`)))

		attrs, err := SharedAttributes{Repo: repo, Keys: keys}.CaseAttributes(context.Background(), "C1")
		if err != nil || attrs != nil {
			t.Fatalf("attributes, err = %v, %v; want none, nil", attrs, err)
		}
	})

	t.Run("a failed read", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(q).WithArgs("C1").WillReturnError(sql.ErrConnDone)

		if _, err := (SharedAttributes{Repo: repo, Keys: keys}).CaseAttributes(context.Background(), "C1"); err == nil {
			t.Fatal("want the read's error")
		}
	})
}

func TestMarkStarted(t *testing.T) {
	t.Run("unknown workflow", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectExec(`UPDATE case_flows`).
			WithArgs(StatusStarting, StatusStarted, "W1").
			WillReturnResult(sqlmock.NewResult(0, 0))

		if err := repo.MarkStarted(context.Background(), "W1"); err != ErrFlowNotFound {
			t.Fatalf("err = %v, want ErrFlowNotFound", err)
		}
	})
}

func TestGet(t *testing.T) {
	columns := []string{"workflow_id", "case_id", "template_id", "manifest_version", "status", "payload", "created_at", "updated_at"}
	now := time.Now()

	t.Run("scans the row", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT workflow_id.* FROM case_flows\s+WHERE workflow_id = \$1`).WithArgs("W1").
			WillReturnRows(sqlmock.NewRows(columns).AddRow("W1", "C1", "export", 4, "STARTED", []byte(`{"a":1}`), now, now))

		f, err := repo.Get(context.Background(), "W1")
		if err != nil {
			t.Fatal(err)
		}
		if f.CaseID != "C1" || f.ManifestVersion != 4 || f.Status != StatusStarted || string(f.Payload) != `{"a":1}` {
			t.Errorf("got %+v", f)
		}
	})

	t.Run("NULL payload", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`FROM case_flows`).
			WillReturnRows(sqlmock.NewRows(columns).AddRow("W1", "C1", "export", 0, "STARTING", nil, now, now))

		f, err := repo.Get(context.Background(), "W1")
		if err != nil || f.Payload != nil {
			t.Fatalf("payload = %q, err = %v; want nil, nil", f.Payload, err)
		}
	})

	t.Run("unknown workflow", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`FROM case_flows`).WillReturnRows(sqlmock.NewRows(columns))

		if _, err := repo.Get(context.Background(), "W1"); err != ErrFlowNotFound {
			t.Fatalf("err = %v, want ErrFlowNotFound", err)
		}
	})
}

func TestMarkCompleted(t *testing.T) {
	t.Run("locks the case before deciding it is finished", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT case_id FROM case_flows`).WithArgs("W1").
			WillReturnRows(sqlmock.NewRows([]string{"case_id"}).AddRow("C1"))
		mock.ExpectExec(`SELECT id FROM cases WHERE id = \$1 FOR UPDATE`).WithArgs("C1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE case_flows SET status`).WithArgs(StatusCompleted, "W1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE cases SET state`).
			WithArgs(CaseFinished, "C1", StatusCompleted).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		found, err := repo.MarkCompleted(context.Background(), "W1")
		if err != nil || !found {
			t.Fatalf("found = %v, err = %v; want true, nil", found, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unknown workflow", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT case_id FROM case_flows`).WithArgs("W1").
			WillReturnRows(sqlmock.NewRows([]string{"case_id"}))
		mock.ExpectCommit()

		found, err := repo.MarkCompleted(context.Background(), "W1")
		if err != nil || found {
			t.Fatalf("found = %v, err = %v; want false, nil", found, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
