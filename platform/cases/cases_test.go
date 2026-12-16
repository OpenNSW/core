// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package cases

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenNSW/core/pagination"
	"github.com/OpenNSW/core/taskflow/store"

	"github.com/OpenNSW/core/platform/authn"
)

// fakeCaseRepo holds cases and, per case, the OU that owns it and in which roles. It
// records each list filter it was asked with.
type fakeCaseRepo struct {
	cases   map[string]Case
	owners  map[string]Owner // case id -> its owning OU and roles
	filters *[]ListFilter
}

// heldRoles returns the roles of o, sorted, in which o's OU holds case id.
func (f fakeCaseRepo) heldRoles(o Owner, id string) []string {
	owner, ok := f.owners[id]
	if !ok || owner.OUHandle != o.OUHandle {
		return nil
	}
	var held []string
	for _, r := range o.Roles {
		if slices.Contains(owner.Roles, r) {
			held = append(held, r)
		}
	}
	slices.Sort(held)
	return held
}

func (f fakeCaseRepo) ListCases(_ context.Context, o Owner, filter ListFilter, _, _ int) ([]Case, int64, error) {
	if f.filters != nil {
		*f.filters = append(*f.filters, filter)
	}
	out := []Case{}
	for id, c := range f.cases {
		if len(f.heldRoles(o, id)) > 0 {
			out = append(out, c)
		}
	}
	return out, int64(len(out)), nil
}

func (f fakeCaseRepo) GetCase(_ context.Context, o Owner, id string) (*Case, []string, error) {
	c, ok := f.cases[id]
	held := f.heldRoles(o, id)
	if !ok || len(held) == 0 {
		return nil, nil, ErrCaseNotFound
	}
	return &c, held, nil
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

// officer is a user of office-a holding roles.
func officer(roles ...string) *authn.Principal {
	return &authn.Principal{Kind: authn.KindUser, OUHandle: "office-a", Roles: roles}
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

// caseFixture is case C1, of type permit, with a traderCompany and an internal attribute, which office-a's OU holds as officer, with
// tasks of several roles.
type caseFixture struct {
	handler     *CaseHandler
	repo        fakeCaseRepo
	tasks       fakeTasks
	taskFilters *[]store.TaskFilter
	listFilters *[]ListFilter
}

func newCaseFixture(t *testing.T) caseFixture {
	t.Helper()
	now := time.Now()
	kind := "permit"
	var listFilters []ListFilter
	repo := fakeCaseRepo{
		cases: map[string]Case{"C1": {ID: "C1", Type: &kind, State: "IN_PROGRESS", CreatedAt: now, UpdatedAt: now,
			Attributes: map[string]any{"traderCompany": map[string]any{"name": "Acme Tea"}, "internal": "x"}}},
		owners:  map[string]Owner{"C1": {OUHandle: "office-a", Roles: []string{"officer"}}},
		filters: &listFilters,
	}
	officerRole := []string{"officer"}
	var taskFilters []store.TaskFilter
	// Every flow on a case files its tasks under the case ID.
	tasks := fakeTasks{filters: &taskFilters, tasks: []store.TaskRecord{
		{TaskID: "n1", CaseID: "C1", ReadRoles: officerRole, TaskType: "APPLICATION", State: "PENDING_USER", TaskTemplateID: "tpl-a"},
		{TaskID: "n2", CaseID: "C1", ReadRoles: officerRole, TaskType: "APPLICATION", State: "COMPLETED", TaskTemplateID: "tpl-b"},
		{TaskID: "n3", CaseID: "C1", ReadRoles: officerRole, TaskType: "SYSTEM", State: "COMPLETED"},
		{TaskID: "n4", CaseID: "C1", ReadRoles: []string{"reviewer"}, TaskType: "REVIEW", State: "PENDING_USER", TaskTemplateID: "tpl-r"},
		{TaskID: "n5", CaseID: "C1", TaskType: "APPLICATION", State: "PENDING_USER", TaskTemplateID: "tpl-none"},
		{TaskID: "other-case", CaseID: "C9", ReadRoles: officerRole, TaskType: "APPLICATION", State: "PENDING_USER"},
	}}
	return caseFixture{
		handler:     newHandler(t, repo, tasks, map[string]string{"officer": "Officer", "reviewer": "Reviewer"}),
		repo:        repo,
		tasks:       tasks,
		taskFilters: &taskFilters,
		listFilters: &listFilters,
	}
}

func newHandler(t *testing.T, repo CaseRepository, tasks TaskLister, roles map[string]string) *CaseHandler {
	t.Helper()
	return NewCaseHandler(NewService(repo, tasks, newSet(t, nil, nil)), roles)
}

func TestCaseHandlerRequiresACatalogRole(t *testing.T) {
	h := newCaseFixture(t).handler
	for name, tc := range map[string]struct {
		p    *authn.Principal
		want int
	}{
		"unauthenticated": {nil, http.StatusUnauthorized},
		"applicant":       {officer("Applicant"), http.StatusForbidden},
		// Only a user reads cases as an owner, whatever roles a client token carries.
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
	h := newCaseFixture(t).handler
	for name, p := range map[string]*authn.Principal{
		"another role": officer("Reviewer"),
		"another OU":   {Kind: authn.KindUser, OUHandle: "office-b", Roles: []string{"Officer"}},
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

func TestCaseHandlerListsTheCasesWithTheirType(t *testing.T) {
	h := newCaseFixture(t).handler
	rec := httptest.NewRecorder()
	h.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases", ""))
	var page pagination.Page[CaseSummary]
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "C1" || page.Items[0].Type != "permit" || page.Items[0].State != "IN_PROGRESS" {
		t.Errorf("items = %+v", page.Items)
	}
}

// ?q= and ?state= reach the list as its filter; ?q= is trimmed. Without WithTypes, ?type=
// is ignored.
func TestCaseHandlerListFilters(t *testing.T) {
	for target, want := range map[string]ListFilter{
		"/api/v1/cases":                         {},
		"/api/v1/cases?q=%20Tea%20":             {Query: "Tea"},
		"/api/v1/cases?state=FINISHED":          {State: "FINISHED"},
		"/api/v1/cases?q=tea&state=IN_PROGRESS": {Query: "tea", State: "IN_PROGRESS"},
		"/api/v1/cases?type=permit&state=":      {},
		"/api/v1/cases?q=%20%20&state=FINISHED": {State: "FINISHED"},
	} {
		f := newCaseFixture(t)
		rec := httptest.NewRecorder()
		f.handler.HandleListCases(rec, requestBy(officer("Officer"), target, ""))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, body %s", target, rec.Code, rec.Body)
			continue
		}
		if !reflect.DeepEqual(*f.listFilters, []ListFilter{want}) {
			t.Errorf("%s: filters = %+v, want %+v", target, *f.listFilters, want)
		}
	}
}

// A state that is neither IN_PROGRESS nor FINISHED is a bad request, not an empty list.
func TestCaseHandlerRejectsAnUnknownState(t *testing.T) {
	for _, state := range []string{"DONE", "in_progress"} {
		f := newCaseFixture(t)
		rec := httptest.NewRecorder()
		f.handler.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases?state="+state, ""))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("state %q: status = %d, want 400", state, rec.Code)
		}
		if len(*f.listFilters) != 0 {
			t.Errorf("state %q: listed with %+v, want no list", state, *f.listFilters)
		}
	}
}

// typedFixture is newCaseFixture with a handler that takes ?type= for the given types.
func typedFixture(t *testing.T, types ...string) caseFixture {
	t.Helper()
	f := newCaseFixture(t)
	f.handler = NewCaseHandler(NewService(f.repo, f.tasks, newSet(t, nil, nil)),
		map[string]string{"officer": "Officer"}, WithTypes(types...))
	return f
}

// With WithTypes, ?type= reaches the list as its filter when it names a listed type, with
// ?q= and ?state= as before. An empty ?type= filters nothing.
func TestCaseHandlerListFiltersByAListedType(t *testing.T) {
	for target, want := range map[string]ListFilter{
		"/api/v1/cases?type=permit":                          {Type: "permit"},
		"/api/v1/cases?type=licence&state=FINISHED&q=report": {Query: "report", State: "FINISHED", Type: "licence"},
		"/api/v1/cases?type=":                                {},
	} {
		f := typedFixture(t, "permit", "licence")
		rec := httptest.NewRecorder()
		f.handler.HandleListCases(rec, requestBy(officer("Officer"), target, ""))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, body %s", target, rec.Code, rec.Body)
			continue
		}
		if !reflect.DeepEqual(*f.listFilters, []ListFilter{want}) {
			t.Errorf("%s: filters = %+v, want %+v", target, *f.listFilters, want)
		}
	}
}

// A type the host did not list is a bad request, not an empty list, and the error names
// the listed types. Types match exactly, so case counts.
func TestCaseHandlerRejectsAnUnlistedType(t *testing.T) {
	for _, caseType := range []string{"renewal", "PERMIT"} {
		f := typedFixture(t, "permit", "licence")
		rec := httptest.NewRecorder()
		f.handler.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases?type="+caseType, ""))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("type %q: status = %d, want 400", caseType, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "permit, licence") {
			t.Errorf("type %q: body %s, want it to name the listed types", caseType, rec.Body)
		}
		if len(*f.listFilters) != 0 {
			t.Errorf("type %q: listed with %+v, want no list", caseType, *f.listFilters)
		}
	}
}

// WithTypes with no types leaves ?type= ignored, as without the option.
func TestCaseHandlerIgnoresTypeWithNoListedTypes(t *testing.T) {
	f := typedFixture(t)
	rec := httptest.NewRecorder()
	f.handler.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases?type=permit", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if !reflect.DeepEqual(*f.listFilters, []ListFilter{{}}) {
		t.Errorf("filters = %+v, want no type", *f.listFilters)
	}
}

func TestCaseHandlerRejectsBadPaging(t *testing.T) {
	h := newCaseFixture(t).handler
	rec := httptest.NewRecorder()
	h.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases?limit=x", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// The detail lists the case's tasks whose read.roles name a role the caller's OU holds on
// the case: a role the caller holds but their OU does not hold on this case lists none.
func TestCaseHandlerDetailListsTheTasksOfTheOwnedRoles(t *testing.T) {
	f := newCaseFixture(t)

	rec := httptest.NewRecorder()
	f.handler.HandleGetCase(rec, requestBy(officer("Reviewer", "Applicant", "Officer"), "/api/v1/cases/C1", "C1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	var got CaseDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "C1" || got.Type != "permit" {
		t.Errorf("case = %+v", got.CaseSummary)
	}
	// n3 is SYSTEM, n4 is for reviewer, which office-a does not hold on C1, n5 lists no
	// read roles, and other-case is another case's.
	var ids []string
	for _, n := range got.WorkflowNodes {
		ids = append(ids, n.ID)
	}
	if !slices.Equal(ids, []string{"n1", "n2"}) {
		t.Errorf("nodes = %v, want n1 and n2", ids)
	}
	// No render config resolves, so each falls back to its template id.
	if n1 := got.WorkflowNodes[0]; n1.State != "IN_PROGRESS" || n1.WorkflowNodeTemplate.Name != "tpl-a" {
		t.Errorf("n1 = %+v", n1)
	}
	want := []store.TaskFilter{{CaseID: "C1", Roles: []string{"officer"}}}
	if !reflect.DeepEqual(*f.taskFilters, want) {
		t.Errorf("filters = %+v, want %+v", *f.taskFilters, want)
	}
}

// Tasks that could not be read are a server error, not a case with no tasks.
func TestCaseHandlerDetailFailsWhenTheTasksCannotBeRead(t *testing.T) {
	f := newCaseFixture(t)
	h := newHandler(t, f.repo, fakeTasks{err: errors.New("db down")}, map[string]string{"officer": "Officer"})

	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Officer"), "/api/v1/cases/C1", "C1"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

// A list that could not be read is a server error, not an empty list.
func TestCaseHandlerListFailsWhenTheCasesCannotBeRead(t *testing.T) {
	h := newHandler(t, failingRepo{err: errors.New("db down")}, fakeTasks{}, map[string]string{"officer": "Officer"})
	rec := httptest.NewRecorder()
	h.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases", ""))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("list: status = %d, want 500", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Officer"), "/api/v1/cases/C1", "C1"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("detail: status = %d, want 500", rec.Code)
	}
}

// failingRepo fails every read with err.
type failingRepo struct{ err error }

func (f failingRepo) ListCases(context.Context, Owner, ListFilter, int, int) ([]Case, int64, error) {
	return nil, 0, f.err
}

func (f failingRepo) GetCase(context.Context, Owner, string) (*Case, []string, error) {
	return nil, nil, f.err
}

func TestCaseHandlerUnknownCase(t *testing.T) {
	h := newCaseFixture(t).handler
	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Officer"), "/api/v1/cases/nope", "nope"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// Catalog roles sharing a token role are all held by a user holding it, so a case owned
// in either is theirs, and its tasks are listed for the one their OU holds it in.
func TestCaseHandlerSharedTokenRole(t *testing.T) {
	var filters []store.TaskFilter
	repo := fakeCaseRepo{
		cases:  map[string]Case{"C1": {ID: "C1"}},
		owners: map[string]Owner{"C1": {OUHandle: "office-a", Roles: []string{"accountant"}}},
	}
	h := newHandler(t, repo, fakeTasks{filters: &filters},
		map[string]string{"accountant": "Office Staff", "officer": "Office Staff"})

	rec := httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Office Staff", "Office Staff"), "/api/v1/cases/C1", "C1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	want := []store.TaskFilter{{CaseID: "C1", Roles: []string{"accountant"}}}
	if !reflect.DeepEqual(filters, want) {
		t.Errorf("filters = %+v, want %+v", filters, want)
	}
}

// A catalog entry mapped to "" must not match a caller whose roles hold an empty string.
func TestCaseHandlerEmptyTokenRole(t *testing.T) {
	h := newHandler(t, fakeCaseRepo{}, fakeTasks{}, map[string]string{"reviewer": ""})
	for _, roles := range [][]string{{""}, {"Reviewer"}, nil} {
		rec := httptest.NewRecorder()
		h.HandleListCases(rec, requestBy(officer(roles...), "/api/v1/cases", ""))
		if rec.Code != http.StatusForbidden {
			t.Errorf("roles %q: status = %d, want 403", roles, rec.Code)
		}
	}
}

// attributesOf returns the "attributes" of the first item of a list response, and of a
// detail response, as raw JSON values: nil when the response has no such key.
func attributesOf(t *testing.T, h *CaseHandler) (list, detail map[string]any, listHas, detailHas bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.HandleListCases(rec, requestBy(officer("Officer"), "/api/v1/cases", ""))
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || len(page.Items) != 1 {
		t.Fatalf("list: status = %d, body %s", rec.Code, rec.Body)
	}
	listAttrs, listHas := page.Items[0]["attributes"].(map[string]any)

	rec = httptest.NewRecorder()
	h.HandleGetCase(rec, requestBy(officer("Officer"), "/api/v1/cases/C1", "C1"))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("detail: status = %d, body %s", rec.Code, rec.Body)
	}
	detailAttrs, detailHas := body["attributes"].(map[string]any)
	return listAttrs, detailAttrs, listHas, detailHas
}

// A handler returns no attributes unless its host names the keys.
func TestCaseHandlerReturnsNoAttributesByDefault(t *testing.T) {
	_, _, listHas, detailHas := attributesOf(t, newCaseFixture(t).handler)
	if listHas || detailHas {
		t.Errorf("attributes returned without WithAttributes: list %t, detail %t", listHas, detailHas)
	}
}

// Only the named keys are returned, whole, in the list and in the detail.
func TestCaseHandlerReturnsTheNamedAttributes(t *testing.T) {
	f := newCaseFixture(t)
	h := NewCaseHandler(NewService(f.repo, f.tasks, newSet(t, nil, nil)),
		map[string]string{"officer": "Officer"}, WithAttributes("traderCompany", "absent"))
	list, detail, listHas, detailHas := attributesOf(t, h)
	want := map[string]any{"traderCompany": map[string]any{"name": "Acme Tea"}}
	if !listHas || !reflect.DeepEqual(list, want) {
		t.Errorf("list attributes = %v, want %v", list, want)
	}
	if !detailHas || !reflect.DeepEqual(detail, want) {
		t.Errorf("detail attributes = %v, want %v", detail, want)
	}
}

// A case with none of the named keys has no attributes in the response.
func TestCaseHandlerLeavesOutAttributesTheCaseLacks(t *testing.T) {
	f := newCaseFixture(t)
	h := NewCaseHandler(NewService(f.repo, f.tasks, newSet(t, nil, nil)),
		map[string]string{"officer": "Officer"}, WithAttributes("absent"))
	if _, _, listHas, detailHas := attributesOf(t, h); listHas || detailHas {
		t.Errorf("attributes returned for a case without them: list %t, detail %t", listHas, detailHas)
	}
}
