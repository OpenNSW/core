// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package cases

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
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

var officers = Owner{OUHandle: "office-a", Roles: []string{"officer"}}

var listColumns = []string{"id", "name", "type", "state", "created_at", "updated_at", "attributes"}

// ownedFrom1 is owned's text for one role, numbered from $1.
const ownedFrom1 = `EXISTS (
	SELECT 1 FROM case_parties
	WHERE case_parties.case_id = cases.id AND case_parties.party_type = 'ou'
	AND case_parties.party_id = $1 AND case_parties.role IN ($2)
)`

func TestListCasesIsTheOwners(t *testing.T) {
	repo, mock := newMockRepo(t)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	name, kind := "Tea", "permit"
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT count(*) FROM cases WHERE `+ownedFrom1)).
		WithArgs("office-a", "officer").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT cases.id, cases.name, cases.type, cases.state, cases.created_at, cases.updated_at, cases.attributes`)+
		`\s+FROM cases\s+WHERE `+regexp.QuoteMeta(ownedFrom1)+
		`\s+ORDER BY cases.created_at DESC\s+`+regexp.QuoteMeta(`OFFSET $3 LIMIT $4`)).
		WithArgs("office-a", "officer", 0, 20).
		WillReturnRows(sqlmock.NewRows(listColumns).
			AddRow("C2", name, kind, "IN_PROGRESS", created, created, []byte(`{"traderCompany":{"name":"Acme Tea"}}`)).
			AddRow("C1", nil, nil, "FINISHED", created, created, nil))

	cases, total, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20)
	if err != nil || total != 2 || len(cases) != 2 {
		t.Fatalf("cases = %+v, total = %d, err = %v", cases, total, err)
	}
	if c := cases[0]; c.ID != "C2" || c.Name == nil || *c.Name != name || c.Type == nil || *c.Type != kind || !c.CreatedAt.Equal(created) {
		t.Errorf("cases[0] = %+v", c)
	}
	if got, want := cases[0].Attributes, map[string]any{"traderCompany": map[string]any{"name": "Acme Tea"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("cases[0].Attributes = %v, want %v", got, want)
	}
	if c := cases[1]; c.ID != "C1" || c.Name != nil || c.Type != nil || c.State != "FINISHED" {
		t.Errorf("cases[1] = %+v", c)
	}
	// A NULL column is an empty object, so a caller can always read a key from it.
	if a := cases[1].Attributes; a == nil || len(a) != 0 {
		t.Errorf("cases[1].Attributes = %#v, want an empty map", a)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Each of the owner's roles is its own placeholder, numbered after the OU handle.
func TestListCasesInAnyRole(t *testing.T) {
	repo, mock := newMockRepo(t)
	owner := Owner{OUHandle: "office-a", Roles: []string{"officer", "reviewer"}}
	mock.ExpectQuery(regexp.QuoteMeta(`party_id = $1 AND case_parties.role IN ($2,$3)`)).
		WithArgs("office-a", "officer", "reviewer").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(regexp.QuoteMeta(`party_id = $1 AND case_parties.role IN ($2,$3)`)+`.*`+regexp.QuoteMeta(`OFFSET $4 LIMIT $5`)).
		WithArgs("office-a", "officer", "reviewer", 40, 20).
		WillReturnRows(sqlmock.NewRows(listColumns))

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

// Each filter adds its condition and its value, numbered after the owner's, in the count
// and the page alike.
func TestListCasesFilters(t *testing.T) {
	const search = `(LOWER(cases.id) LIKE $3 ESCAPE '\' OR LOWER(cases.name) LIKE $3 ESCAPE '\')`
	for name, tc := range map[string]struct {
		filter ListFilter
		where  string
		args   []any
	}{
		"query": {ListFilter{Query: "Tea"}, ` AND ` + search, []any{"%tea%"}},
		// \, % and _ match only themselves.
		"query with wildcards": {ListFilter{Query: `50%_A\b`}, ` AND ` + search, []any{`%50\%\_a\\b%`}},
		"state":                {ListFilter{State: "FINISHED"}, ` AND cases.state = $3`, []any{"FINISHED"}},
		"type":                 {ListFilter{Type: "permit"}, ` AND cases.type = $3`, []any{"permit"}},
		"all": {
			ListFilter{Query: "tea", State: "IN_PROGRESS", Type: "permit"},
			` AND ` + search + ` AND cases.state = $4 AND cases.type = $5`,
			[]any{"%tea%", "IN_PROGRESS", "permit"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, mock := newMockRepo(t)
			args := append([]any{"office-a", "officer"}, tc.args...)
			mock.ExpectQuery(regexp.QuoteMeta(`SELECT count(*) FROM cases WHERE ` + ownedFrom1 + tc.where)).
				WithArgs(toValues(args)...).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			n := len(args)
			mock.ExpectQuery(regexp.QuoteMeta(ownedFrom1+tc.where) + `\s+ORDER BY cases.created_at DESC\s+` +
				regexp.QuoteMeta(fmt.Sprintf(`OFFSET $%d LIMIT $%d`, n+1, n+2))).
				WithArgs(toValues(append(args, 0, 20))...).
				WillReturnRows(sqlmock.NewRows(listColumns))

			if _, _, err := repo.ListCases(context.Background(), officers, tc.filter, 0, 20); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// toValues converts args for sqlmock's WithArgs.
func toValues(args []any) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, a := range args {
		out[i] = a
	}
	return out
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
		mock.ExpectQuery(`SELECT cases.id`).WillReturnError(boom)
		if _, _, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
	t.Run("row", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT cases.id`).WillReturnRows(sqlmock.NewRows(listColumns).
			AddRow("C1", nil, nil, "IN_PROGRESS", time.Now(), time.Now(), nil).RowError(0, boom))
		if _, _, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20); !errors.Is(err, boom) {
			t.Errorf("err = %v, want the underlying error", err)
		}
	})
}

// An owner with no OU or no role owns nothing, without a query.
func TestCasesOfNoOwner(t *testing.T) {
	repo, mock := newMockRepo(t)
	for _, o := range []Owner{{Roles: []string{"officer"}}, {OUHandle: "office-a"}} {
		if cases, total, err := repo.ListCases(context.Background(), o, ListFilter{}, 0, 20); err != nil || total != 0 || cases == nil || len(cases) != 0 {
			t.Errorf("%+v: cases = %v, total = %d, err = %v", o, cases, total, err)
		}
		if _, _, err := repo.GetCase(context.Background(), o, "C1"); !errors.Is(err, ErrCaseNotFound) {
			t.Errorf("%+v: err = %v, want ErrCaseNotFound", o, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

const getCaseQuery = `
		SELECT cases.id, cases.name, cases.type, cases.state, cases.created_at, cases.updated_at, cases.attributes, case_parties.role
		FROM cases
		JOIN case_parties ON case_parties.case_id = cases.id
		WHERE cases.id = $1 AND case_parties.party_type = 'ou'
		AND case_parties.party_id = $2 AND case_parties.role IN ($3,$4)
		ORDER BY case_parties.role
	`

var getColumns = append(slices.Clone(listColumns), "role")

// The case comes back with each role, of those asked about, in which the OU holds it.
func TestGetCase(t *testing.T) {
	repo, mock := newMockRepo(t)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := created.Add(time.Hour)
	mock.ExpectQuery(regexp.QuoteMeta(getCaseQuery)).
		WithArgs("C1", "office-a", "officer", "reviewer").
		WillReturnRows(sqlmock.NewRows(getColumns).
			AddRow("C1", "Tea", "permit", "IN_PROGRESS", created, updated, []byte(`{"traderCompany":{"name":"Acme Tea"}}`), "officer").
			AddRow("C1", "Tea", "permit", "IN_PROGRESS", created, updated, []byte(`{"traderCompany":{"name":"Acme Tea"}}`), "reviewer"))

	c, roles, err := repo.GetCase(context.Background(), Owner{OUHandle: "office-a", Roles: []string{"officer", "reviewer"}}, "C1")
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != "C1" || c.Name == nil || *c.Name != "Tea" || c.Type == nil || *c.Type != "permit" || c.State != "IN_PROGRESS" ||
		!c.CreatedAt.Equal(created) || !c.UpdatedAt.Equal(updated) {
		t.Errorf("case = %+v", c)
	}
	if !slices.Equal(roles, []string{"officer", "reviewer"}) {
		t.Errorf("roles = %v, want officer and reviewer", roles)
	}
	if got, want := c.Attributes, map[string]any{"traderCompany": map[string]any{"name": "Acme Tea"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("Attributes = %v, want %v", got, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A case that does not exist, or that the owner holds in none of its roles, is not found.
func TestGetCaseNotOwned(t *testing.T) {
	repo, mock := newMockRepo(t)
	mock.ExpectQuery(regexp.QuoteMeta(`WHERE cases.id = $1`)).
		WithArgs("C1", "office-a", "officer").
		WillReturnRows(sqlmock.NewRows(getColumns))

	if _, _, err := repo.GetCase(context.Background(), officers, "C1"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("err = %v, want ErrCaseNotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A database failure is a failure, not a missing case.
func TestGetCasePropagatesFailures(t *testing.T) {
	t.Run("query", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`WHERE cases.id`).WillReturnError(sql.ErrConnDone)
		_, _, err := repo.GetCase(context.Background(), officers, "C1")
		if !errors.Is(err, sql.ErrConnDone) || errors.Is(err, ErrCaseNotFound) {
			t.Fatalf("err = %v, want the underlying error", err)
		}
	})
	t.Run("row", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`WHERE cases.id`).WillReturnRows(sqlmock.NewRows(getColumns).
			AddRow("C1", nil, nil, "IN_PROGRESS", time.Now(), time.Now(), nil, "officer").RowError(0, sql.ErrConnDone))
		_, _, err := repo.GetCase(context.Background(), officers, "C1")
		if !errors.Is(err, sql.ErrConnDone) || errors.Is(err, ErrCaseNotFound) {
			t.Fatalf("err = %v, want the underlying error", err)
		}
	})
}

// cases.attributes is a JSON object. JSON null reads as an empty one; anything else that
// is not an object is a failure naming the case, not a case with no attributes.
func TestAttributesThatAreNotObjects(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t.Run("null", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`WHERE cases.id`).WillReturnRows(sqlmock.NewRows(getColumns).
			AddRow("C1", nil, nil, "IN_PROGRESS", created, created, []byte(`null`), "officer"))
		c, _, err := repo.GetCase(context.Background(), officers, "C1")
		if err != nil || c.Attributes == nil || len(c.Attributes) != 0 {
			t.Fatalf("attributes = %#v, err = %v, want an empty map", c, err)
		}
	})
	t.Run("list", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT cases.id`).WillReturnRows(sqlmock.NewRows(listColumns).
			AddRow("C1", nil, nil, "IN_PROGRESS", created, created, []byte(`[1]`)))
		_, _, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20)
		if err == nil || !strings.Contains(err.Error(), "case C1: attributes") {
			t.Fatalf("err = %v, want one naming case C1's attributes", err)
		}
	})
	t.Run("get", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`WHERE cases.id`).WillReturnRows(sqlmock.NewRows(getColumns).
			AddRow("C1", nil, nil, "IN_PROGRESS", created, created, []byte(`"text"`), "officer"))
		_, _, err := repo.GetCase(context.Background(), officers, "C1")
		if err == nil || errors.Is(err, ErrCaseNotFound) || !strings.Contains(err.Error(), "case C1: attributes") {
			t.Fatalf("err = %v, want one naming case C1's attributes", err)
		}
	})
}

// A number keeps its text, so an integer above 2^53 is not rounded and one beyond
// float64's range, which jsonb stores, does not fail the read.
func TestAttributesKeepTheirNumbersExact(t *testing.T) {
	const raw = `{"big":9007199254740993,"huge":1e400,"small":7}`
	want := map[string]any{"big": json.Number("9007199254740993"), "huge": json.Number("1e400"), "small": json.Number("7")}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t.Run("list", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`SELECT count\(\*\) FROM cases`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`SELECT cases.id`).WillReturnRows(sqlmock.NewRows(listColumns).
			AddRow("C1", nil, nil, "IN_PROGRESS", created, created, []byte(raw)))
		cases, _, err := repo.ListCases(context.Background(), officers, ListFilter{}, 0, 20)
		if err != nil || len(cases) != 1 || !reflect.DeepEqual(cases[0].Attributes, want) {
			t.Fatalf("cases = %+v, err = %v, want attributes %v", cases, err, want)
		}
	})
	t.Run("get", func(t *testing.T) {
		repo, mock := newMockRepo(t)
		mock.ExpectQuery(`WHERE cases.id`).WillReturnRows(sqlmock.NewRows(getColumns).
			AddRow("C1", nil, nil, "IN_PROGRESS", created, created, []byte(raw), "officer"))
		c, _, err := repo.GetCase(context.Background(), officers, "C1")
		if err != nil || !reflect.DeepEqual(c.Attributes, want) {
			t.Fatalf("case = %+v, err = %v, want attributes %v", c, err, want)
		}
	})
	// The response carries the numbers as they were stored.
	t.Run("response", func(t *testing.T) {
		out, err := json.Marshal(want)
		if err != nil || string(out) != `{"big":9007199254740993,"huge":1e400,"small":7}` {
			t.Fatalf("json = %s, err = %v", out, err)
		}
	})
}
