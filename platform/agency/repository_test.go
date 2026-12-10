// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package agency

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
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

var rowColumns = []string{"id", "name", "state", "created_at", "updated_at", "attributes"}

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
	mock.ExpectQuery(`SELECT id, name, state, created_at, updated_at, attributes\s+FROM cases\s+WHERE EXISTS .*`+
		regexp.QuoteMeta(`party_id = $1 AND case_parties.role IN ($2)`)+
		`.*ORDER BY created_at DESC\s+`+regexp.QuoteMeta(`OFFSET $3 LIMIT $4`)).
		WithArgs("agency-a", "officer", 0, 20).
		WillReturnRows(sqlmock.NewRows(rowColumns).
			AddRow("C2", name, "IN_PROGRESS", created, created, []byte(`{"traderCompany":{"name":"Tea Co"}}`)).
			AddRow("C1", nil, "FINISHED", created, created, []byte(`{}`)))

	cases, total, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20)
	if err != nil || total != 2 || len(cases) != 2 {
		t.Fatalf("cases = %+v, total = %d, err = %v", cases, total, err)
	}
	if cases[0].ID != "C2" || cases[0].Name == nil || *cases[0].Name != name || !cases[0].CreatedAt.Equal(created) {
		t.Errorf("cases[0] = %+v", cases[0])
	}
	if want := map[string]any{"traderCompany": map[string]any{"name": "Tea Co"}}; !reflect.DeepEqual(cases[0].Attributes, want) {
		t.Errorf("cases[0].Attributes = %v, want %v", cases[0].Attributes, want)
	}
	if cases[1].ID != "C1" || cases[1].Name != nil || cases[1].State != "FINISHED" {
		t.Errorf("cases[1] = %+v", cases[1])
	}
	if cases[1].Attributes == nil || len(cases[1].Attributes) != 0 {
		t.Errorf("cases[1].Attributes = %#v, want an empty map", cases[1].Attributes)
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
		WillReturnRows(sqlmock.NewRows(rowColumns))

	cases, total, err := repo.ListCases(context.Background(), owner, ListFilter{}, 40, 20)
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
		if _, _, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
	t.Run("page", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT id, name`).WillReturnError(boom)
		if _, _, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
	t.Run("row", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT id, name`).WillReturnRows(sqlmock.NewRows(rowColumns).
			AddRow("C1", nil, "IN_PROGRESS", time.Now(), time.Now(), []byte(`{}`)).RowError(0, boom))
		if _, _, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
}

// An owner with no OU or no role owns nothing, without a query.
func TestCasesOfNoOwner(t *testing.T) {
	repo, mock := newMockRepo(t)
	for _, o := range []Owner{{Roles: []string{"officer"}}, {OUHandle: "agency-a"}} {
		if cases, total, err := repo.ListCases(context.Background(), o, ListFilter{Query: "tea"}, 0, 20); err != nil || total != 0 || cases == nil || len(cases) != 0 {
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
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id, name, state, created_at, updated_at, attributes FROM cases WHERE id = $1 AND `+ownedFrom2)).
		WithArgs("C1", "agency-a", "officer").
		WillReturnRows(sqlmock.NewRows(rowColumns).AddRow("C1", "Tea", "IN_PROGRESS", created, updated, []byte(`{"flow":"EXPORT"}`)))

	c, err := repo.GetCase(context.Background(), officers, "C1")
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != "C1" || c.Name == nil || *c.Name != "Tea" || c.State != "IN_PROGRESS" ||
		!c.CreatedAt.Equal(created) || !c.UpdatedAt.Equal(updated) || c.Attributes["flow"] != "EXPORT" {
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
		WillReturnRows(sqlmock.NewRows(rowColumns))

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

// Attributes that are NULL or JSON null read as no attributes, and ones that are not a JSON
// object fail the read rather than showing a case without them.
func TestScanCaseAttributes(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		raw     any
		wantErr bool
	}{
		"NULL":       {raw: nil},
		"JSON null":  {raw: []byte(`null`)},
		"empty":      {raw: []byte(`{}`)},
		"not object": {raw: []byte(`["flow"]`), wantErr: true},
		"malformed":  {raw: []byte(`{`), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			repo, mock := newMockRepo(t)
			mock.ExpectQuery(`FROM cases WHERE id`).
				WillReturnRows(sqlmock.NewRows(rowColumns).AddRow("C1", nil, "IN_PROGRESS", now, now, tc.raw))
			c, err := repo.GetCase(context.Background(), officers, "C1")
			if tc.wantErr {
				if err == nil || errors.Is(err, ErrCaseNotFound) {
					t.Fatalf("err = %v, want a decode error", err)
				}
				return
			}
			if err != nil || c.Attributes == nil || len(c.Attributes) != 0 {
				t.Fatalf("attributes = %#v, err = %v, want an empty map", c.Attributes, err)
			}
		})
	}
}

// q and state are ANDed onto the owner's condition in both the count and the page, as
// placeholders numbered after the owner's. q matches id or name ignoring case, with its
// LIKE escape character and wildcards escaped.
func TestListCasesFiltered(t *testing.T) {
	repo, mock := newMockRepo(t)
	cond := regexp.QuoteMeta(`party_id = $1 AND case_parties.role IN ($2)
) AND (LOWER(cases.id) LIKE $3 ESCAPE '\' OR LOWER(cases.name) LIKE $3 ESCAPE '\') AND cases.state = $4`)
	query := `%50\%\_off\\%`
	mock.ExpectQuery(`SELECT count\(\*\) FROM cases WHERE EXISTS .*`+cond).
		WithArgs("agency-a", "officer", query, "FINISHED").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`SELECT id, name, state, created_at, updated_at, attributes\s+FROM cases\s+WHERE EXISTS .*`+cond+
		`\s+ORDER BY created_at DESC\s+`+regexp.QuoteMeta(`OFFSET $5 LIMIT $6`)).
		WithArgs("agency-a", "officer", query, "FINISHED", 0, 20).
		WillReturnRows(sqlmock.NewRows(rowColumns).AddRow("C1", "50% OFF TEA", "FINISHED", time.Now(), time.Now(), []byte(`{}`)))

	cases, total, err := repo.ListCases(context.Background(), officers, ListFilter{Query: `50%_OFF\`, State: "FINISHED"}, 0, 20)
	if err != nil || total != 1 || len(cases) != 1 {
		t.Fatalf("cases = %+v, total = %d, err = %v", cases, total, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEscapeLike(t *testing.T) {
	for in, want := range map[string]string{
		"tea":        "tea",
		"50%":        `50\%`,
		"a_b":        `a\_b`,
		`back\slash`: `back\\slash`,
		`%_\`:        `\%\_\\`,
	} {
		if got := escapeLike(in); got != want {
			t.Errorf("escapeLike(%q) = %q, want %q", in, got, want)
		}
	}
}

// Attribute filters follow q and state, one condition per key in key order, with the key
// in the query (so an index on attributes->>'key' serves it) and the value bound.
func TestListCasesByAttributes(t *testing.T) {
	repo, mock := newMockRepo(t)
	cond := regexp.QuoteMeta(`AND case_parties.role IN ($2)
) AND cases.state = $3 AND cases.attributes->>'flow' = $4 AND cases.attributes->>'port' = $5`)
	mock.ExpectQuery(`SELECT count\(\*\) FROM cases WHERE EXISTS .*`+cond).
		WithArgs("agency-a", "officer", "IN_PROGRESS", "EXPORT", "CMB").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`FROM cases\s+WHERE EXISTS .*`+cond+`.*`+regexp.QuoteMeta(`OFFSET $6 LIMIT $7`)).
		WithArgs("agency-a", "officer", "IN_PROGRESS", "EXPORT", "CMB", 0, 20).
		WillReturnRows(sqlmock.NewRows(rowColumns))

	filter := ListFilter{State: "IN_PROGRESS", Attributes: map[string]string{"port": "CMB", "flow": "EXPORT"}}
	if _, _, err := repo.ListCases(context.Background(), officers, filter, 0, 20); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The repository checks attribute keys itself, so a caller that skips the handler still
// cannot put an arbitrary key into the query; it is refused without one.
func TestListCasesRefusesABadAttributeKey(t *testing.T) {
	repo, mock := newMockRepo(t)
	filter := ListFilter{Attributes: map[string]string{"flow' OR '1'='1": "x"}}
	if _, _, err := repo.ListCases(context.Background(), officers, filter, 0, 20); err == nil {
		t.Fatal("err = nil, want the key refused")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
