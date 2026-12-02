// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package agency

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func newMockRepo(t *testing.T) (CaseRepository, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewCaseRepository(db), mock
}

var officers = Owner{OUHandle: "agency-a", Roles: []string{"officer"}}

// ownedFrom2 is owned's text for one role, numbered from $2.
const ownedFrom2 = `EXISTS (
	SELECT 1 FROM case_parties
	WHERE case_parties.case_id = cases.id AND case_parties.party_type = 'ou'
	AND case_parties.party_id = $2 AND case_parties.role IN ($3)
)`

var caseColumns = []string{"id", "name", "state", "created_at", "updated_at"}

func TestListCasesIsTheOwners(t *testing.T) {
	repo, mock := newMockRepo(t)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	name := "Tea"
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT count(*) FROM cases WHERE EXISTS (
	SELECT 1 FROM case_parties
	WHERE case_parties.case_id = cases.id AND case_parties.party_type = 'ou'
	AND case_parties.party_id = $1 AND case_parties.role IN ($2)
)`)).
		WithArgs("agency-a", "officer").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectQuery(`SELECT id, name, state, created_at, updated_at\s+FROM cases\s+WHERE EXISTS .*`+
		regexp.QuoteMeta(`party_id = $1 AND case_parties.role IN ($2)`)+
		`.*ORDER BY created_at DESC\s+`+regexp.QuoteMeta(`OFFSET $3 LIMIT $4`)).
		WithArgs("agency-a", "officer", 0, 20).
		WillReturnRows(sqlmock.NewRows(caseColumns).
			AddRow("C2", name, "IN_PROGRESS", created, created).
			AddRow("C1", nil, "FINISHED", created, created))

	cases, total, err := repo.ListCases(context.Background(), officers, 0, 20)
	if err != nil || total != 2 || len(cases) != 2 {
		t.Fatalf("cases = %+v, total = %d, err = %v", cases, total, err)
	}
	if cases[0].ID != "C2" || cases[0].Name == nil || *cases[0].Name != name || !cases[0].CreatedAt.Equal(created) {
		t.Errorf("cases[0] = %+v", cases[0])
	}
	if cases[1].ID != "C1" || cases[1].Name != nil || cases[1].State != "FINISHED" {
		t.Errorf("cases[1] = %+v", cases[1])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Each of the owner's roles is its own placeholder, numbered after the OU handle.
func TestListCasesInAnyRole(t *testing.T) {
	repo, mock := newMockRepo(t)
	owner := Owner{OUHandle: "agency-a", Roles: []string{"officer", "reviewer"}}
	mock.ExpectQuery(regexp.QuoteMeta(`party_id = $1 AND case_parties.role IN ($2,$3)`)).
		WithArgs("agency-a", "officer", "reviewer").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(regexp.QuoteMeta(`party_id = $1 AND case_parties.role IN ($2,$3)`)+`.*`+regexp.QuoteMeta(`OFFSET $4 LIMIT $5`)).
		WithArgs("agency-a", "officer", "reviewer", 40, 20).
		WillReturnRows(sqlmock.NewRows(caseColumns))

	cases, total, err := repo.ListCases(context.Background(), owner, 40, 20)
	if err != nil || total != 0 {
		t.Fatalf("total = %d, err = %v", total, err)
	}
	if cases == nil || len(cases) != 0 {
		t.Errorf("cases = %#v, want an empty slice", cases)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListCasesPropagatesFailures(t *testing.T) {
	boom := errors.New("connection refused")

	t.Run("count", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnError(boom)
		if _, _, err := repo.ListCases(context.Background(), officers, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
	t.Run("page", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT id, name`).WillReturnError(boom)
		if _, _, err := repo.ListCases(context.Background(), officers, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
	t.Run("row", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT id, name`).WillReturnRows(sqlmock.NewRows(caseColumns).
			AddRow("C1", nil, "IN_PROGRESS", time.Now(), time.Now()).RowError(0, boom))
		if _, _, err := repo.ListCases(context.Background(), officers, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
}

// An owner with no OU or no role owns nothing, without a query.
func TestCasesOfNoOwner(t *testing.T) {
	repo, mock := newMockRepo(t)
	for _, o := range []Owner{{Roles: []string{"officer"}}, {OUHandle: "agency-a"}} {
		if cases, total, err := repo.ListCases(context.Background(), o, 0, 20); err != nil || total != 0 || cases == nil || len(cases) != 0 {
			t.Errorf("%+v: cases = %v, total = %d, err = %v", o, cases, total, err)
		}
		if _, err := repo.GetCase(context.Background(), o, "C1"); !errors.Is(err, ErrCaseNotFound) {
			t.Errorf("%+v: err = %v, want ErrCaseNotFound", o, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGetCase(t *testing.T) {
	repo, mock := newMockRepo(t)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := created.Add(time.Hour)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id, name, state, created_at, updated_at FROM cases WHERE id = $1 AND `+ownedFrom2)).
		WithArgs("C1", "agency-a", "officer").
		WillReturnRows(sqlmock.NewRows(caseColumns).AddRow("C1", "Tea", "IN_PROGRESS", created, updated))

	c, err := repo.GetCase(context.Background(), officers, "C1")
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != "C1" || c.Name == nil || *c.Name != "Tea" || c.State != "IN_PROGRESS" ||
		!c.CreatedAt.Equal(created) || !c.UpdatedAt.Equal(updated) {
		t.Errorf("case = %+v", c)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A case that does not exist, or that the owner does not own, is not found.
func TestGetCaseNotOwned(t *testing.T) {
	repo, mock := newMockRepo(t)
	mock.ExpectQuery(regexp.QuoteMeta(`FROM cases WHERE id = $1 AND EXISTS`)).
		WithArgs("C1", "agency-a", "officer").
		WillReturnRows(sqlmock.NewRows(caseColumns))

	if _, err := repo.GetCase(context.Background(), officers, "C1"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("err = %v, want ErrCaseNotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A database failure is a failure, not a missing case.
func TestGetCasePropagatesFailures(t *testing.T) {
	repo, mock := newMockRepo(t)
	mock.ExpectQuery(`FROM cases WHERE id`).WillReturnError(sql.ErrConnDone)

	_, err := repo.GetCase(context.Background(), officers, "C1")
	if !errors.Is(err, sql.ErrConnDone) || errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("err = %v, want the underlying error", err)
	}
}
