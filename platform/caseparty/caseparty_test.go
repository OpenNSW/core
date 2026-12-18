// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package caseparty

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func newMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

const wantUpsert = `INSERT INTO case_parties (case_id, role, party_type, party_id, assigned_by, created_at, updated_at) ` +
	`VALUES ($1, $2, $3, $4, $5, $6, $7) ` +
	`ON CONFLICT (case_id, role) DO UPDATE SET party_type = EXCLUDED.party_type, party_id = EXCLUDED.party_id, ` +
	`assigned_by = EXCLUDED.assigned_by, updated_at = EXCLUDED.updated_at`

// recentUTC matches a UTC time.Time within a minute of now.
type recentUTC struct{}

func (recentUTC) Match(v driver.Value) bool {
	ts, ok := v.(time.Time)
	return ok && ts.Location() == time.UTC && time.Since(ts) >= 0 && time.Since(ts) < time.Minute
}

// Assigning a role upserts on (case_id, role), so a second assignment replaces the holder
// rather than adding one: the update sets the party, its assigner and updated_at, and
// keeps the row's created_at.
func TestAssignReplacesTheHolder(t *testing.T) {
	db, mock := newMockDB(t)
	by := "user-1"
	mock.ExpectExec(regexp.QuoteMeta(wantUpsert)).
		WithArgs("C1", "agent", TypeOU, "agent-ou", by, recentUTC{}, recentUTC{}).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := Assign(context.Background(), db, Party{CaseID: "C1", Role: "agent", Type: TypeOU, ID: "agent-ou", AssignedBy: &by})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A party no user assigned has a NULL assigned_by, which also clears an earlier holder's.
func TestAssignWithoutAssigner(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(regexp.QuoteMeta(wantUpsert)).
		WithArgs("C1", "agent", TypeOU, "agent-ou", nil, recentUTC{}, recentUTC{}).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := Assign(context.Background(), db, Party{CaseID: "C1", Role: "agent", Type: TypeOU, ID: "agent-ou"}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A CreatedAt the caller sets is the one inserted; updated_at is still the current time.
func TestAssignKeepsAGivenCreatedAt(t *testing.T) {
	db, mock := newMockDB(t)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mock.ExpectExec(regexp.QuoteMeta(wantUpsert)).
		WithArgs("C1", "applicant", TypeOU, "acme", nil, created, recentUTC{}).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := Assign(context.Background(), db, Party{CaseID: "C1", Role: "applicant", Type: TypeOU, ID: "acme", CreatedAt: created})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Given a transaction, Assign writes on it, so the assignment commits or rolls back with
// the transaction's other writes.
func TestAssignInATransaction(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(wantUpsert)).
		WithArgs("C1", "agent", TypeOU, "agent-ou", nil, recentUTC{}, recentUTC{}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Assign(context.Background(), tx, Party{CaseID: "C1", Role: "agent", Type: TypeOU, ID: "agent-ou"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// recordingExecer records the statements run on it.
type recordingExecer struct{ queries []string }

func (r *recordingExecer) ExecContext(_ context.Context, query string, _ ...any) (sql.Result, error) {
	r.queries = append(r.queries, query)
	return sqlmock.NewResult(0, 1), nil
}

// Assign writes only on the Execer it is given, never on a connection of its own.
func TestAssignUsesTheGivenExecer(t *testing.T) {
	var ex recordingExecer
	if err := Assign(context.Background(), &ex, Party{CaseID: "C1", Role: "agent", Type: TypeOU, ID: "agent-ou"}); err != nil {
		t.Fatal(err)
	}
	if len(ex.queries) != 1 || ex.queries[0] != wantUpsert {
		t.Errorf("queries = %q, want the upsert once", ex.queries)
	}
}

// A database failure comes back wrapped, not swallowed.
func TestAssignPropagatesFailures(t *testing.T) {
	db, mock := newMockDB(t)
	boom := errors.New("connection refused")
	mock.ExpectExec(regexp.QuoteMeta(wantUpsert)).WillReturnError(boom)

	err := Assign(context.Background(), db, Party{CaseID: "C1", Role: "agent", Type: TypeOU, ID: "agent-ou"})
	if !errors.Is(err, boom) {
		t.Errorf("got %v, want the underlying error", err)
	}
}

func TestAssignRequiresEveryKey(t *testing.T) {
	db, mock := newMockDB(t)
	full := Party{CaseID: "C1", Role: "agent", Type: TypeOU, ID: "agent-ou"}
	for name, p := range map[string]Party{
		"no case id":    {Role: full.Role, Type: full.Type, ID: full.ID},
		"no role":       {CaseID: full.CaseID, Type: full.Type, ID: full.ID},
		"no party type": {CaseID: full.CaseID, Role: full.Role, ID: full.ID},
		"no party id":   {CaseID: full.CaseID, Role: full.Role, Type: full.Type},
	} {
		if err := Assign(context.Background(), db, p); err == nil {
			t.Errorf("%s: Assign = nil error, want one", name)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRolesOf(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT role FROM case_parties WHERE case_id = $1 AND ((party_type = $2 AND party_id = $3))`)).
		WithArgs("C1", TypeOU, "acme").
		WillReturnRows(sqlmock.NewRows([]string{"role"}).AddRow("applicant").AddRow("agent"))

	roles, err := NewRepository(db).RolesOf(context.Background(), "C1", OU("acme"))
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) != 2 || !roles["applicant"] || !roles["agent"] {
		t.Errorf("roles = %v, want applicant and agent", roles)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// With several parties, a role held by any of them counts.
func TestRolesOfAnyParty(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT role FROM case_parties WHERE case_id = $1 AND `+
		`((party_type = $2 AND party_id = $3) OR (party_type = $4 AND party_id = $5))`)).
		WithArgs("C1", TypeOU, "acme", TypeUser, "user-1").
		WillReturnRows(sqlmock.NewRows([]string{"role"}).AddRow("officer"))

	roles, err := NewRepository(db).RolesOf(context.Background(), "C1", OU("acme"), Ref{Type: TypeUser, ID: "user-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) != 1 || !roles["officer"] {
		t.Errorf("roles = %v, want officer", roles)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A case that does not exist, or that the party is not on, holds no roles: an empty map,
// not an error, so the caller is denied rather than failed.
func TestRolesOfNoMatch(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT role FROM case_parties`).
		WithArgs("gone", TypeOU, "acme").
		WillReturnRows(sqlmock.NewRows([]string{"role"}))

	roles, err := NewRepository(db).RolesOf(context.Background(), "gone", OU("acme"))
	if err != nil {
		t.Fatalf("got error %v, want none", err)
	}
	if roles == nil || len(roles) != 0 {
		t.Errorf("roles = %v, want an empty map", roles)
	}
}

// A database failure is a real one and must not be flattened into "no roles".
func TestRolesOfPropagatesFailures(t *testing.T) {
	db, mock := newMockDB(t)
	boom := errors.New("connection refused")
	mock.ExpectQuery(`SELECT role FROM case_parties`).WillReturnError(boom)

	if _, err := NewRepository(db).RolesOf(context.Background(), "C1", OU("acme")); !errors.Is(err, boom) {
		t.Errorf("got %v, want the underlying error", err)
	}
}

// A failure while reading the rows is a failure too.
func TestRolesOfPropagatesRowFailures(t *testing.T) {
	db, mock := newMockDB(t)
	boom := errors.New("connection reset")
	mock.ExpectQuery(`SELECT role FROM case_parties`).
		WillReturnRows(sqlmock.NewRows([]string{"role"}).AddRow("applicant").RowError(0, boom))

	if _, err := NewRepository(db).RolesOf(context.Background(), "C1", OU("acme")); !errors.Is(err, boom) {
		t.Errorf("got %v, want the underlying error", err)
	}
}

// No case or no party: nothing to match, so no query.
func TestRolesOfSkipsTheQuery(t *testing.T) {
	db, mock := newMockDB(t)
	repo := NewRepository(db)
	for name, call := range map[string]func() (map[string]bool, error){
		"no case id": func() (map[string]bool, error) { return repo.RolesOf(context.Background(), "", OU("acme")) },
		"no parties": func() (map[string]bool, error) { return repo.RolesOf(context.Background(), "C1") },
	} {
		roles, err := call()
		if err != nil || len(roles) != 0 {
			t.Errorf("%s: roles = %v, err = %v; want none, nil", name, roles, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

const wantHolderOf = `SELECT party_type, party_id FROM case_parties WHERE case_id = $1 AND role = $2`

func TestHolderOf(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(regexp.QuoteMeta(wantHolderOf)).WithArgs("C1", "applicant").
		WillReturnRows(sqlmock.NewRows([]string{"party_type", "party_id"}).AddRow(TypeOU, "acme"))

	got, err := NewRepository(db).HolderOf(context.Background(), "C1", "applicant")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != OU("acme") {
		t.Errorf("holder = %+v, want OU acme", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A role no party holds, or a case that does not exist, has no holder, and that is not an error.
func TestHolderOfNone(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(regexp.QuoteMeta(wantHolderOf)).WithArgs("C1", "agent").
		WillReturnRows(sqlmock.NewRows([]string{"party_type", "party_id"}))

	got, err := NewRepository(db).HolderOf(context.Background(), "C1", "agent")
	if err != nil || got != nil {
		t.Fatalf("holder = %+v, err = %v; want none", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestHolderOfPropagatesFailures(t *testing.T) {
	db, mock := newMockDB(t)
	boom := errors.New("connection refused")
	mock.ExpectQuery(regexp.QuoteMeta(wantHolderOf)).WillReturnError(boom)

	if _, err := NewRepository(db).HolderOf(context.Background(), "C1", "applicant"); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the underlying error", err)
	}
}
