// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package cases

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/OpenNSW/core/taskflow/store"

	"github.com/OpenNSW/core/platform/authn"
)

// The owner's OU holds C1 as both officer and reviewer, so the detail carries both roles
// and the tasks of either.
func TestServiceGetReturnsTheOwnedRolesAndTheirTasks(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var filters []store.TaskFilter
	repo := fakeCaseRepo{
		cases:  map[string]Case{"C1": {ID: "C1", State: "IN_PROGRESS", CreatedAt: created, UpdatedAt: created}},
		owners: map[string]Owner{"C1": {OUHandle: "office-a", Roles: []string{"officer", "reviewer"}}},
	}
	tasks := fakeTasks{filters: &filters, tasks: []store.TaskRecord{
		{TaskID: "n1", CaseID: "C1", ReadRoles: []string{"officer"}, TaskType: "APPLICATION", State: "QUEUED_EXTERNALLY", CreatedAt: created, UpdatedAt: created},
		{TaskID: "n2", CaseID: "C1", ReadRoles: []string{"reviewer"}, TaskType: "REVIEW", State: "PENDING_USER", CreatedAt: created, UpdatedAt: created},
		{TaskID: "n3", CaseID: "C1", ReadRoles: []string{"auditor"}, TaskType: "AUDIT", State: "PENDING_USER"},
	}}
	svc := NewService(repo, tasks, newSet(t, nil, nil))

	d, err := svc.Get(context.Background(), Owner{OUHandle: "office-a", Roles: []string{"auditor", "officer", "reviewer"}}, "C1")
	if err != nil {
		t.Fatal(err)
	}
	if d.ID != "C1" || !slices.Equal(d.OwnedRoles, []string{"officer", "reviewer"}) {
		t.Errorf("detail = %+v", d)
	}
	want := []WorkflowNode{
		{ID: "n1", CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z",
			WorkflowNodeTemplate: WorkflowNodeTemplate{Type: "APPLICATION"}, State: "QUEUED_EXTERNALLY", DependsOn: []string{}},
		{ID: "n2", CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z",
			WorkflowNodeTemplate: WorkflowNodeTemplate{Type: "REVIEW"}, State: "IN_PROGRESS", DependsOn: []string{}},
	}
	if !reflect.DeepEqual(d.Nodes, want) {
		t.Errorf("nodes = %+v, want %+v", d.Nodes, want)
	}
	if !reflect.DeepEqual(filters, []store.TaskFilter{{CaseID: "C1", Roles: []string{"officer", "reviewer"}}}) {
		t.Errorf("filters = %+v", filters)
	}
}

// A case the owner does not hold is not found, and its tasks are not read.
func TestServiceGetNotOwned(t *testing.T) {
	var filters []store.TaskFilter
	svc := NewService(fakeCaseRepo{}, fakeTasks{filters: &filters}, newSet(t, nil, nil))
	if _, err := svc.Get(context.Background(), officers, "C1"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("err = %v, want ErrCaseNotFound", err)
	}
	if len(filters) != 0 {
		t.Errorf("tasks read with %+v, want none", filters)
	}
}

// roleless is a CaseRepository that returns every case with no roles, breaking its
// contract.
type roleless struct{ fakeCaseRepo }

func (roleless) GetCase(_ context.Context, _ Owner, id string) (*Case, []string, error) {
	return &Case{ID: id}, nil, nil
}

// A case returned with no roles is not found, and its tasks are not read: an empty role
// filter would list every task on the case.
func TestServiceGetRefusesACaseWithNoRoles(t *testing.T) {
	var filters []store.TaskFilter
	tasks := fakeTasks{filters: &filters, tasks: []store.TaskRecord{
		{TaskID: "n1", CaseID: "C1", ReadRoles: []string{"auditor"}, TaskType: "AUDIT"},
	}}
	svc := NewService(roleless{}, tasks, newSet(t, nil, nil))
	if _, err := svc.Get(context.Background(), officers, "C1"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("err = %v, want ErrCaseNotFound", err)
	}
	if len(filters) != 0 {
		t.Errorf("tasks read with %+v, want none", filters)
	}
}

// extraRole is a CaseRepository that returns every case with the auditor role on top of
// the owner's, breaking its contract.
type extraRole struct{ fakeCaseRepo }

func (extraRole) GetCase(_ context.Context, o Owner, id string) (*Case, []string, error) {
	return &Case{ID: id}, append([]string{"auditor"}, o.Roles...), nil
}

// A role the repository returns that the owner does not hold is dropped: its tasks are not
// listed, and it is not among the owned roles.
func TestServiceGetKeepsOnlyTheOwnersRoles(t *testing.T) {
	var filters []store.TaskFilter
	tasks := fakeTasks{filters: &filters, tasks: []store.TaskRecord{
		{TaskID: "n1", CaseID: "C1", ReadRoles: []string{"auditor"}, TaskType: "AUDIT"},
		{TaskID: "n2", CaseID: "C1", ReadRoles: []string{"officer"}, TaskType: "APPLICATION"},
	}}
	svc := NewService(extraRole{}, tasks, newSet(t, nil, nil))
	d, err := svc.Get(context.Background(), Owner{OUHandle: "office-a", Roles: []string{"officer"}}, "C1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.OwnedRoles, []string{"officer"}) {
		t.Errorf("owned roles = %v, want [officer]", d.OwnedRoles)
	}
	if len(d.Nodes) != 1 || d.Nodes[0].ID != "n2" {
		t.Errorf("nodes = %+v, want only n2", d.Nodes)
	}
	if !reflect.DeepEqual(filters, []store.TaskFilter{{CaseID: "C1", Roles: []string{"officer"}}}) {
		t.Errorf("filters = %+v", filters)
	}
}

func TestServiceGetFailsWhenTheTasksCannotBeRead(t *testing.T) {
	boom := errors.New("db down")
	repo := fakeCaseRepo{
		cases:  map[string]Case{"C1": {ID: "C1"}},
		owners: map[string]Owner{"C1": officers},
	}
	svc := NewService(repo, fakeTasks{err: boom}, newSet(t, nil, nil))
	if _, err := svc.Get(context.Background(), officers, "C1"); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the task store's error", err)
	}
}

func TestServiceListPassesTheFilter(t *testing.T) {
	var filters []ListFilter
	repo := fakeCaseRepo{
		cases:   map[string]Case{"C1": {ID: "C1"}, "C2": {ID: "C2"}},
		owners:  map[string]Owner{"C1": officers},
		filters: &filters,
	}
	svc := NewService(repo, fakeTasks{}, newSet(t, nil, nil))

	filter := ListFilter{Query: "tea", State: "IN_PROGRESS", Type: "permit"}
	cases, total, err := svc.List(context.Background(), officers, filter, 0, 20)
	if err != nil || total != 1 || len(cases) != 1 || cases[0].ID != "C1" {
		t.Fatalf("cases = %+v, total = %d, err = %v", cases, total, err)
	}
	if !reflect.DeepEqual(filters, []ListFilter{filter}) {
		t.Errorf("filters = %+v, want %+v", filters, filter)
	}
}

func TestOwnerOf(t *testing.T) {
	r := NewOwnerResolver(map[string]string{
		"officer":    "Office Staff",
		"accountant": "Office Staff",
		"reviewer":   "Reviewer",
		"unmapped":   "",
	})
	user := func(roles ...string) *authn.Principal {
		return &authn.Principal{Kind: authn.KindUser, OUHandle: "office-a", Roles: roles}
	}
	for name, tc := range map[string]struct {
		p      *authn.Principal
		want   Owner
		wantOK bool
	}{
		// Catalog roles sharing a token role all come with it, sorted and without repeats.
		"shared token role": {user("Office Staff", "Office Staff"), Owner{OUHandle: "office-a", Roles: []string{"accountant", "officer"}}, true},
		"several":           {user("Reviewer", "Other", "Office Staff"), Owner{OUHandle: "office-a", Roles: []string{"accountant", "officer", "reviewer"}}, true},
		"no catalog role":   {user("Other"), Owner{}, false},
		"empty token role":  {user(""), Owner{}, false},
		"no roles":          {user(), Owner{}, false},
		"client":            {&authn.Principal{Kind: authn.KindClient, ClientID: "svc", Roles: []string{"Reviewer"}}, Owner{}, false},
		"nil":               {nil, Owner{}, false},
	} {
		got, ok := r.OwnerOf(context.Background(), tc.p)
		if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: OwnerOf = %+v, %v; want %+v, %v", name, got, ok, tc.want, tc.wantOK)
		}
	}
}
