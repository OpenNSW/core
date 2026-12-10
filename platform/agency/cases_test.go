// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package agency

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/OpenNSW/core/pagination"
	"github.com/OpenNSW/core/taskflow/store"

	"github.com/OpenNSW/core/platform/authn"
)

// fakeCaseRepo holds cases and, per case, the OU that owns it and in which roles.
type fakeCaseRepo struct {
	cases  map[string]Case
	owners map[string]Owner // case id -> its owning OU and roles
	// parties, when set, adds owners per case, for a case several OUs hold roles on.
	parties map[string][]Owner
	// filters, when set, records each filter ListCases is asked with.
	filters *[]ListFilter
}

func (f fakeCaseRepo) owns(o Owner, id string) bool {
	holds := func(owner Owner) bool {
		return owner.OUHandle == o.OUHandle && slices.ContainsFunc(o.Roles, func(r string) bool { return slices.Contains(owner.Roles, r) })
	}
	if owner, ok := f.owners[id]; ok && holds(owner) {
		return true
	}
	return slices.ContainsFunc(f.parties[id], holds)
}

func (f fakeCaseRepo) ListCases(_ context.Context, o Owner, filter ListFilter, _, _ int) ([]Case, int64, error) {
	if f.filters != nil {
		*f.filters = append(*f.filters, filter)
	}
	out := []Case{}
	for id, c := range f.cases {
		if f.owns(o, id) {
			out = append(out, c)
		}
	}
	return out, int64(len(out)), nil
}

func (f fakeCaseRepo) GetCase(_ context.Context, o Owner, id string) (*Case, error) {
	c, ok := f.cases[id]
	if !ok || !f.owns(o, id) {
		return nil, ErrCaseNotFound
	}
	return &c, nil
}

// fakeTasks answers GetTasks the way core's store does, through TaskFilter.Matches, and
// records each filter it was asked with.
type fakeTasks struct {
	tasks   []store.TaskRecord
	filters *[]store.TaskFilter
	// err, when set, is a failed read.
	err error
}

func (f fakeTasks) GetTasks(_ context.Context, filter store.TaskFilter) ([]store.TaskRecord, error) {
	if f.filters != nil {
		*f.filters = append(*f.filters, filter)
	}
	if f.err != nil {
		return nil, f.err
	}
	var out []store.TaskRecord
	for _, t := range f.tasks {
		if filter.Matches(t) {
			out = append(out, t)
		}
	}
	return out, nil
}

// officer is a user of agency-a holding roles.
func officer(roles ...string) *authn.Principal {
	return &authn.Principal{Kind: authn.KindUser, OUHandle: "agency-a", Roles: roles}
}

// requestBy builds a request authenticated as p, or unauthenticated when p is nil.
func requestBy(p *authn.Principal, target string, id string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if id != "" {
		r.SetPathValue("id", id)
	}
	if p != nil {
		r = r.WithContext(authn.ContextWithPrincipal(r.Context(), p))
	}
	return r
}

// newCaseFixture serves case C1, owned by agency-a's OU as officer, with tasks of several
// roles, and returns the filters its task store is asked with.
func newCaseFixture(t *testing.T) (*CaseHandler, *[]store.TaskFilter) {
	t.Helper()
	now := time.Now()
	repo := fakeCaseRepo{
		cases:  map[string]Case{"C1": {ID: "C1", State: "IN_PROGRESS", CreatedAt: now, UpdatedAt: now}},
		owners: map[string]Owner{"C1": {OUHandle: "agency-a", Roles: []string{"officer"}}},
	}
	officerRole := []string{"officer"}
	var filters []store.TaskFilter
	// Every flow on a case files its tasks under the case ID.
	tasks := fakeTasks{filters: &filters, tasks: []store.TaskRecord{
		{TaskID: "n1", CaseID: "C1", ReadRoles: officerRole, TaskType: "APPLICATION", State: "PENDING_USER", TaskTemplateID: "tpl-a"},
		{TaskID: "n2", CaseID: "C1", ReadRoles: officerRole, TaskType: "APPLICATION", State: "COMPLETED", TaskTemplateID: "tpl-b"},
		{TaskID: "n3", CaseID: "C1", ReadRoles: officerRole, TaskType: "SYSTEM", State: "COMPLETED"},
		{TaskID: "n4", CaseID: "C1", ReadRoles: []string{"reviewer"}, TaskType: "REVIEW", State: "PENDING_USER", TaskTemplateID: "tpl-r"},
		{TaskID: "n5", CaseID: "C1", TaskType: "APPLICATION", State: "PENDING_USER", TaskTemplateID: "tpl-none"},
		{TaskID: "other-case", CaseID: "C9", ReadRoles: officerRole, TaskType: "APPLICATION", State: "PENDING_USER"},
	}}
	return NewCaseHandler(repo, tasks, newSet(t, nil, nil), map[string]string{"officer": "Officer", "reviewer": "Reviewer"}), &filters
}

func TestCaseHandlerRequiresACatalogRole(t *testing.T) {
	h, _ := newCaseFixture(t)
	for name, tc := range map[string]struct {
		p    *authn.Principal
		want int
	}{
		"unauthenticated": {nil, http.StatusUnauthorized},
		"applicant":       {officer("Applicant"), http.StatusForbidden},
		// Only a user can be an officer, whatever roles a client token carries.
		"client":      {&authn.Principal{Kind: authn.KindClient, ClientID: "service-client", Roles: []string{"Officer"}}, http.StatusForbidden},
		"officer":     {officer("Officer"), http.StatusOK},
		"mixed roles": {officer("Applicant", "Officer"), http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(tc.p, "/api/v1/cases", ""))
		if rec.Code != tc.want {
			t.Errorf("list as %s: status = %d, want %d", name, rec.Code, tc.want)
		}
		rec = httptest.NewRecorder()
		h.HandleGetCase(rec, requestBy(tc.p, "/api/v1/cases/C1", "C1"))
		if rec.Code != tc.want {
			t.Errorf("detail as %s: status = %d, want %d", name, rec.Code, tc.want)
		}
	}
}

// A case is shown only to an OU that owns it, in a role the caller's token holds.
func TestCaseHandlerShowsOnlyTheCallersCases(t *testing.T) {
	h, _ := newCaseFixture(t)
	for name, p := range map[string]*authn.Principal{
		"another role": officer("Reviewer"),
		"another OU":   {Kind: authn.KindUser, OUHandle: "agency-b", Roles: []string{"Officer"}},
	} {
		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(p, "/api/v1/cases", ""))
		var page pagination.Page[CaseSummary]
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || len(page.Items) != 0 {
			t.Errorf("list as %s: status = %d, body %s, want no cases", name, rec.Code, rec.Body)
		}
		rec = httptest.NewRecorder()
		h.HandleGetCase(rec, requestBy(p, "/api/v1/cases/C1", "C1"))
		if rec.Code != http.StatusNotFound {
			t.Errorf("detail as %s: status = %d, want 404", name, rec.Code)
		}
	}
}

// The detail lists the case's tasks the officer may read: those whose read.roles name a
// catalog role they hold, asking the store once for the case with those catalog roles.
func TestCaseHandlerDetailListsTheReadableTasks(t *testing.T) {
	h, filters := newCaseFixture(t)

	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Reviewer", "Applicant", "Officer"), "/api/v1/cases/C1", "C1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	var got CaseDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// n3 is SYSTEM, n5 lists no read roles, and other-case is another case's.
	var ids []string
	for _, n := range got.WorkflowNodes {
		ids = append(ids, n.ID)
	}
	if !slices.Equal(ids, []string{"n1", "n2", "n4"}) {
		t.Errorf("nodes = %v, want n1, n2 and n4", ids)
	}
	// No render config resolves, so each falls back to its template id.
	if n1 := got.WorkflowNodes[0]; n1.State != "IN_PROGRESS" || n1.WorkflowNodeTemplate.Name != "tpl-a" {
		t.Errorf("n1 = %+v", n1)
	}
	// The catalog roles, not the token roles; a token role outside the catalog adds none.
	want := []store.TaskFilter{{CaseID: "C1", Roles: []string{"officer", "reviewer"}}}
	if !reflect.DeepEqual(*filters, want) {
		t.Errorf("filters = %+v, want %+v", *filters, want)
	}
}

// Tasks that could not be read are a server error, not a case with no tasks.
func TestCaseHandlerDetailFailsWhenTheTasksCannotBeRead(t *testing.T) {
	h, _ := newCaseFixture(t)
	h.tasks = fakeTasks{err: errors.New("db down")}

	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Officer"), "/api/v1/cases/C1", "C1"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func TestCaseHandlerUnknownCase(t *testing.T) {
	h, _ := newCaseFixture(t)
	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Officer"), "/api/v1/cases/nope", "nope"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// Catalog roles sharing a token role are all held by an officer holding it, so a case
// owned in either is theirs.
func TestCaseHandlerSharedTokenRole(t *testing.T) {
	var filters []store.TaskFilter
	repo := fakeCaseRepo{
		cases:  map[string]Case{"C1": {ID: "C1"}},
		owners: map[string]Owner{"C1": {OUHandle: "agency-a", Roles: []string{"accountant"}}},
	}
	h := NewCaseHandler(repo, fakeTasks{filters: &filters}, newSet(t, nil, nil),
		map[string]string{"accountant": "Agency Officer", "officer": "Agency Officer"})

	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Agency Officer", "Agency Officer"), "/api/v1/cases/C1", "C1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	want := []store.TaskFilter{{CaseID: "C1", Roles: []string{"accountant", "officer"}}}
	if !reflect.DeepEqual(filters, want) {
		t.Errorf("filters = %+v, want %+v", filters, want)
	}
}

// A catalog entry mapped to "" must not match a caller whose roles hold an empty string.
func TestCaseHandlerEmptyTokenRole(t *testing.T) {
	h := NewCaseHandler(fakeCaseRepo{}, fakeTasks{}, newSet(t, nil, nil), map[string]string{"reviewer": ""})
	for _, roles := range [][]string{{""}, {"Reviewer"}, nil} {
		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(officer(roles...), "/api/v1/cases", ""))
		if rec.Code != http.StatusForbidden {
			t.Errorf("roles %q: status = %d, want 403", roles, rec.Code)
		}
	}
}

// Each listed case carries its attributes, and a case with none carries an empty object,
// so a client can read attributes.<key> from every row.
func TestCaseHandlerListsAttributes(t *testing.T) {
	now := time.Now()
	owner := Owner{OUHandle: "agency-a", Roles: []string{"officer"}}
	repo := fakeCaseRepo{
		cases: map[string]Case{
			"C1": {ID: "C1", State: "IN_PROGRESS", CreatedAt: now, UpdatedAt: now,
				Attributes: map[string]any{"traderCompany": map[string]any{"name": "Tea Co"}}},
			"C2": {ID: "C2", State: "IN_PROGRESS", CreatedAt: now, UpdatedAt: now},
		},
		owners: map[string]Owner{"C1": owner, "C2": owner},
	}
	h := NewCaseHandler(repo, fakeTasks{}, newSet(t, nil, nil), map[string]string{"officer": "Officer"})

	rec := httptest.NewRecorder()
	h.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases", ""))
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s, err = %v", rec.Code, rec.Body, err)
	}
	got := map[string]any{}
	for _, item := range page.Items {
		got[item["id"].(string)] = item["attributes"]
	}
	want := map[string]any{
		"C1": map[string]any{"traderCompany": map[string]any{"name": "Tea Co"}},
		"C2": map[string]any{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("attributes by case = %v, want %v", got, want)
	}
}

// The list passes q and state on to the repository; an empty value is no filter, and
// paging parameters are still read alongside them.
func TestCaseHandlerListFilters(t *testing.T) {
	for target, want := range map[string]ListFilter{
		"/api/v1/cases":                {},
		"/api/v1/cases?q=&state=":      {},
		"/api/v1/cases?q=Tea":          {Query: "Tea"},
		"/api/v1/cases?state=FINISHED": {State: "FINISHED"},
		"/api/v1/cases?q=50%25_off&state=IN_PROGRESS&offset=50&limit=10": {Query: "50%_off", State: "IN_PROGRESS"},
	} {
		var filters []ListFilter
		h := NewCaseHandler(fakeCaseRepo{filters: &filters}, fakeTasks{}, newSet(t, nil, nil), map[string]string{"officer": "Officer"})

		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(officer("Officer"), target, ""))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, body %s", target, rec.Code, rec.Body)
			continue
		}
		if !reflect.DeepEqual(filters, []ListFilter{want}) {
			t.Errorf("%s: filters = %+v, want %+v", target, filters, want)
		}
	}
}

// A parameter the list doesn't read, one given twice, or an unknown state is refused
// before the repository is asked, rather than listing cases unfiltered.
func TestCaseHandlerRefusesABadListQuery(t *testing.T) {
	for _, target := range []string{
		"/api/v1/cases?flow=EXPORT",
		"/api/v1/cases?Q=tea",
		"/api/v1/cases?q=tea&q=coffee",
		"/api/v1/cases?state=DONE",
		"/api/v1/cases?state=in_progress",
		"/api/v1/cases?offset=-1",
	} {
		var filters []ListFilter
		h := NewCaseHandler(fakeCaseRepo{filters: &filters}, fakeTasks{}, newSet(t, nil, nil), map[string]string{"officer": "Officer"})

		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(officer("Officer"), target, ""))
		if rec.Code != http.StatusBadRequest || len(filters) != 0 {
			t.Errorf("%s: status = %d, repository asked %d times, want 400 and none", target, rec.Code, len(filters))
		}
	}
}

// Who may list is checked before the query: a caller without a catalog role is refused
// as such, whatever the query says.
func TestCaseHandlerChecksTheRoleBeforeTheQuery(t *testing.T) {
	h := NewCaseHandler(fakeCaseRepo{}, fakeTasks{}, newSet(t, nil, nil), map[string]string{"officer": "Officer"})
	rec := httptest.NewRecorder()
	h.HandleListCases(rec, requestBy(officer("Applicant"), "/api/v1/cases?flow=EXPORT", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

// A key named by WithAttributeFilters is a query parameter whose value the list keeps
// cases with; an empty value is no filter, and a key not named is still refused.
func TestCaseHandlerAttributeFilters(t *testing.T) {
	for target, want := range map[string]ListFilter{
		"/api/v1/cases?flow=EXPORT":             {Attributes: map[string]string{"flow": "EXPORT"}},
		"/api/v1/cases?flow=&port=CMB":          {Attributes: map[string]string{"port": "CMB"}},
		"/api/v1/cases?flow=EXPORT&q=tea":       {Query: "tea", Attributes: map[string]string{"flow": "EXPORT"}},
		"/api/v1/cases?flow=":                   {},
		"/api/v1/cases?state=FINISHED&port=CMB": {State: "FINISHED", Attributes: map[string]string{"port": "CMB"}},
	} {
		var filters []ListFilter
		h := NewCaseHandler(fakeCaseRepo{filters: &filters}, fakeTasks{}, newSet(t, nil, nil),
			map[string]string{"officer": "Officer"}, WithAttributeFilters("flow", "port"))

		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(officer("Officer"), target, ""))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, body %s", target, rec.Code, rec.Body)
			continue
		}
		if !reflect.DeepEqual(filters, []ListFilter{want}) {
			t.Errorf("%s: filters = %+v, want %+v", target, filters, want)
		}
	}

	for _, target := range []string{"/api/v1/cases?hs=0902", "/api/v1/cases?flow=EXPORT&flow=IMPORT"} {
		h := NewCaseHandler(fakeCaseRepo{}, fakeTasks{}, newSet(t, nil, nil),
			map[string]string{"officer": "Officer"}, WithAttributeFilters("flow", "port"))
		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(officer("Officer"), target, ""))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", target, rec.Code)
		}
	}
}

// A key that could change the query, or that is already a list parameter, is refused
// when the handler is built rather than on a request. A key named twice is one filter.
func TestAttributeFilterKeys(t *testing.T) {
	for _, key := range []string{"flow", "traderCompany", "_private", "port2"} {
		if err := CheckAttributeFilters(key); err != nil {
			t.Errorf("CheckAttributeFilters(%q) = %v, want nil", key, err)
		}
	}
	for _, key := range []string{"", "2flow", "flo'w", "trade-flow", "traderCompany.name", "/flow", "q", "state", "offset", "limit"} {
		if err := CheckAttributeFilters(key); err == nil {
			t.Errorf("CheckAttributeFilters(%q) = nil, want an error", key)
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("NewCaseHandler with attribute filter %q did not panic", key)
				}
			}()
			NewCaseHandler(fakeCaseRepo{}, fakeTasks{}, newSet(t, nil, nil), map[string]string{"officer": "Officer"}, WithAttributeFilters(key))
		}()
	}

	h := NewCaseHandler(fakeCaseRepo{}, fakeTasks{}, newSet(t, nil, nil), map[string]string{"officer": "Officer"},
		WithAttributeFilters("port", "flow"), WithAttributeFilters("flow"))
	if !slices.Equal(h.attributeFilters, []string{"flow", "port"}) {
		t.Errorf("attributeFilters = %v, want flow and port once each", h.attributeFilters)
	}
}

// In a single window the catalog maps trader and cha, and case_parties records the trader
// company's OU as trader and the CHA company's OU as cha. A user sees a consignment their
// OU holds in a role their token carries, and nothing of another company's.
func TestCaseHandlerTraderAndCHAMode(t *testing.T) {
	now := time.Now()
	consignment := func(id string) Case {
		return Case{ID: id, State: "IN_PROGRESS", CreatedAt: now, UpdatedAt: now}
	}
	repo := fakeCaseRepo{
		cases: map[string]Case{"CN-1": consignment("CN-1"), "CN-2": consignment("CN-2"), "CN-3": consignment("CN-3")},
		parties: map[string][]Owner{
			"CN-1": {{OUHandle: "adam", Roles: []string{"trader"}}, {OUHandle: "chas", Roles: []string{"cha"}}},
			"CN-2": {{OUHandle: "xyz", Roles: []string{"trader"}}, {OUHandle: "adam", Roles: []string{"cha"}}},
			"CN-3": {{OUHandle: "xyz", Roles: []string{"trader"}}},
		},
	}
	h := NewCaseHandler(repo, fakeTasks{}, newSet(t, nil, nil), map[string]string{"trader": "Trader", "cha": "CHA"})
	user := func(ou string, roles ...string) *authn.Principal {
		return &authn.Principal{Kind: authn.KindUser, OUHandle: ou, Roles: roles}
	}

	for name, tc := range map[string]struct {
		p    *authn.Principal
		want []string
	}{
		"trader":                       {user("adam", "Trader"), []string{"CN-1"}},
		"trader and CHA":               {user("adam", "Trader", "CHA"), []string{"CN-1", "CN-2"}},
		"CHA":                          {user("adam", "CHA"), []string{"CN-2"}},
		"the CHA another trader chose": {user("chas", "CHA"), []string{"CN-1"}},
		"another company":              {user("other", "Trader", "CHA"), nil},
	} {
		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(tc.p, "/api/v1/cases", ""))
		var page pagination.Page[CaseSummary]
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body %s", name, rec.Code, rec.Body)
		}
		var ids []string
		for _, c := range page.Items {
			ids = append(ids, c.ID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, tc.want) {
			t.Errorf("%s: cases = %v, want %v", name, ids, tc.want)
		}
	}

	// A consignment the user's company holds only as CHA is not theirs as a trader.
	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(user("adam", "Trader"), "/api/v1/cases/CN-2", "CN-2"))
	if rec.Code != http.StatusNotFound {
		t.Errorf("detail of CN-2 as adam's trader: status = %d, want 404", rec.Code)
	}
}
