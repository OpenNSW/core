// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package cases reads the cases a caller's organizational unit (OU) owns, and the tasks on
// them the caller may read. An OU owns a case in a role when case_parties records it in
// that role. Service is the Go API a host calls; CaseHandler serves the same list and
// detail over HTTP.
package cases

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/taskflow/store"

	"github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/tasks"
)

// TaskLister is the narrow surface Service needs from the task store: the tasks of a case
// whose task templates list, in read.roles, one of the given roles. core's task store
// satisfies it. Service never asks with no roles, which would list every task of the case:
// Get refuses a case its CaseRepository returns with none.
type TaskLister interface {
	// A non-nil error means the tasks could not be read, not that there are none.
	GetTasks(ctx context.Context, filter store.TaskFilter) ([]store.TaskRecord, error)
}

// Service reads the cases an owner owns: a page of them, or one with its tasks.
type Service struct {
	repo      CaseRepository
	tasks     TaskLister
	artifacts *artifact.Set // resolves each task's render config for its title
}

// NewService creates a Service.
func NewService(repo CaseRepository, tasks TaskLister, artifacts *artifact.Set) *Service {
	return &Service{repo: repo, tasks: tasks, artifacts: artifacts}
}

// Detail is one case with the roles its owner holds on it and the tasks on it they may read.
type Detail struct {
	Case
	// OwnedRoles are the roles, sorted, in which the owner's OU holds the case: never
	// empty.
	OwnedRoles []string
	// Nodes are the tasks of every flow on the case whose read.roles name one of
	// OwnedRoles, except SYSTEM tasks.
	Nodes []WorkflowNode
}

// WorkflowNode is one task of any workflow in a case.
type WorkflowNode struct {
	// ID is the task's ID (one run of a TASK node), not the node's ID in the workflow definition.
	ID                   string               `json:"id"`
	CreatedAt            string               `json:"createdAt"`
	UpdatedAt            string               `json:"updatedAt"`
	WorkflowNodeTemplate WorkflowNodeTemplate `json:"workflowNodeTemplate"`
	State                string               `json:"state"`
	DependsOn            []string             `json:"depends_on"`
}

// WorkflowNodeTemplate carries a task's display name and type.
type WorkflowNodeTemplate struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Type        string `json:"type"`
}

// List returns one page of the cases owner owns that filter matches, newest first, and
// their total. An owner with no OU or no role owns none.
func (s *Service) List(ctx context.Context, owner Owner, filter ListFilter, offset, limit int) ([]Case, int64, error) {
	return s.repo.ListCases(ctx, owner, filter, offset, limit)
}

// Get returns case id if owner owns it, else ErrCaseNotFound, as for a case that does not
// exist. Its tasks are listed only for the roles of owner.Roles in which owner's OU holds
// the case. Get keeps only those of the roles the repository returns, so a repository
// that returns another role never lists that role's tasks, and a case left with none is
// ErrCaseNotFound too, since listing its tasks with no roles would list all of them.
func (s *Service) Get(ctx context.Context, owner Owner, id string) (*Detail, error) {
	c, owned, err := s.repo.GetCase(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	var roles []string
	for _, r := range owned {
		if slices.Contains(owner.Roles, r) {
			roles = append(roles, r)
		}
	}
	if len(roles) == 0 {
		return nil, ErrCaseNotFound
	}
	// Every flow on the case files its tasks under the case ID.
	records, err := s.tasks.GetTasks(ctx, store.TaskFilter{CaseID: id, Roles: roles})
	if err != nil {
		return nil, err
	}
	nodes := make([]WorkflowNode, 0, len(records))
	for _, t := range records {
		if t.TaskType == "SYSTEM" {
			continue
		}
		nodes = append(nodes, toNode(t, tasks.Title(ctx, tasks.RenderConfigs(s.artifacts), t)))
	}
	return &Detail{Case: *c, OwnedRoles: roles, Nodes: nodes}, nil
}

// OwnerResolver tells which Owner an authenticated caller reads cases as.
type OwnerResolver struct {
	tokenRoles map[string][]string // token role -> the catalog roles mapped to it
}

// NewOwnerResolver creates an OwnerResolver. roles is the catalog's Roles map, from
// catalog role to token role.
func NewOwnerResolver(roles map[string]string) OwnerResolver {
	tokenRoles := make(map[string][]string, len(roles))
	for role, tokenRole := range roles {
		// An empty token role would match a caller whose roles hold an empty string.
		if tokenRole != "" {
			tokenRoles[tokenRole] = append(tokenRoles[tokenRole], role)
		}
	}
	return OwnerResolver{tokenRoles: tokenRoles}
}

// OwnerOf returns p as an Owner: their OU and the catalog roles their token holds, sorted.
// ok is false unless p is a user holding the token role of any catalog role: a machine
// client never reads cases as an owner. A user's roles come from their token, so they hold
// them in every case.
func (r OwnerResolver) OwnerOf(ctx context.Context, p *authn.Principal) (owner Owner, ok bool) {
	var roles []string
	if p != nil && p.Kind == authn.KindUser {
		for _, tokenRole := range p.Roles {
			roles = append(roles, r.tokenRoles[tokenRole]...)
		}
	}
	if len(roles) == 0 {
		slog.WarnContext(ctx, "cases: case access denied, no catalog role held")
		return Owner{}, false
	}
	slices.Sort(roles)
	return Owner{OUHandle: p.OUHandle, Roles: slices.Compact(roles)}, true
}

// toNode maps a task record to the node states a case's action list groups by: a task in
// none of the states listed below is IN_PROGRESS. name is the node's title (see
// tasks.Title).
func toNode(t store.TaskRecord, name string) WorkflowNode {
	state := "IN_PROGRESS"
	switch t.State {
	case "COMPLETED", "FAILED", "QUEUED_EXTERNALLY", store.StateCancelled, store.StateOnHold:
		state = t.State
	}
	return WorkflowNode{
		ID:        t.TaskID,
		CreatedAt: t.CreatedAt.Format(time.RFC3339),
		UpdatedAt: t.UpdatedAt.Format(time.RFC3339),
		WorkflowNodeTemplate: WorkflowNodeTemplate{
			Name: name,
			Type: t.TaskType,
		},
		State:     state,
		DependsOn: []string{},
	}
}
