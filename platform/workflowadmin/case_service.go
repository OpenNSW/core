// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package workflowadmin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/taskflow/store"

	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/tasks"
)

// ErrCaseNotFound is returned when no cases row exists for an id.
var ErrCaseNotFound = errors.New("case not found")

// FlowLister lists a case's flows, oldest first. *caseflow.Service satisfies it.
type FlowLister interface {
	Flows(ctx context.Context, caseID string) ([]caseflow.Flow, error)
}

// CaseRow is the case itself, in the admin's view of it.
type CaseRow struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// Type is the kind of case, a value the host defines; empty when the case has none.
	Type string `json:"type,omitempty"`
	// CreatedBy is the ID of the user who created the case; empty when none is recorded.
	CreatedBy string `json:"createdBy,omitempty"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// CaseNodeTemplate carries a task's display name and type, in the shape the applicant-
// and officer-facing case views use.
type CaseNodeTemplate struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// CaseNode is one task of any flow on a case, for the admin view: the task store's own
// state, not the label a service's own case view gives it (see cases.Service), since this
// is a diagnostic view, not the applicant's or officer's own.
type CaseNode struct {
	ID                   string           `json:"id"`
	CreatedAt            string           `json:"createdAt"`
	UpdatedAt            string           `json:"updatedAt"`
	WorkflowNodeTemplate CaseNodeTemplate `json:"workflowNodeTemplate"`
	State                string           `json:"state"`
}

// CaseDetail is the response of Handler.HandleGetCase: any case, whichever service
// opened it, since every case shares the one ID space — every task on it
// whatever its read roles, and its flows by workflow ID, which an admin opens with
// Handler.HandleGetWorkflowEngineStatus.
type CaseDetail struct {
	CaseRow
	WorkflowNodes []CaseNode      `json:"workflowNodes"`
	Flows         []caseflow.View `json:"flows"`
}

// CaseService builds the admin's view of a case: the `cases` row, task store, and
// caseflow that every case runs on, whichever service opened it. A service that keeps its
// own record of a case gives that record the case's ID, so one ID addresses both. What a
// service shows on its own case view, and the ownership check it makes there, stays with
// that service; this is the part every admin view of a case needs identically, so there is
// only one of it.
type CaseService struct {
	db        *sql.DB
	taskStore TaskStore
	flows     FlowLister
	artifacts *artifact.Set
}

// NewCaseService creates a CaseService on the app's shared *sql.DB.
func NewCaseService(db *sql.DB, taskStore TaskStore, flows FlowLister, artifacts *artifact.Set) *CaseService {
	return &CaseService{db: db, taskStore: taskStore, flows: flows, artifacts: artifacts}
}

// GetCaseDetail returns id's case, with no ownership check: any caller holding the admin
// scope may fetch any case, whichever service opened it.
func (s *CaseService) GetCaseDetail(ctx context.Context, id string) (*CaseDetail, error) {
	row, err := s.getCaseRow(ctx, id)
	if err != nil {
		return nil, err
	}

	rawTasks, err := s.taskStore.GetTasks(ctx, store.TaskFilter{CaseID: id})
	if err != nil {
		return nil, fmt.Errorf("list tasks of case %s: %w", id, err)
	}
	nodes := make([]CaseNode, 0, len(rawTasks))
	for _, t := range rawTasks {
		if t.TaskType == "SYSTEM" {
			continue
		}
		nodes = append(nodes, CaseNode{
			ID:        t.TaskID,
			CreatedAt: t.CreatedAt.Format(time.RFC3339),
			UpdatedAt: t.UpdatedAt.Format(time.RFC3339),
			WorkflowNodeTemplate: CaseNodeTemplate{
				Name: tasks.Title(ctx, tasks.RenderConfigs(s.artifacts), t),
				Type: t.TaskType,
			},
			State: t.State,
		})
	}

	flows, err := s.flows.Flows(ctx, id)
	if err != nil {
		return nil, err
	}
	views := make([]caseflow.View, 0, len(flows))
	for _, f := range flows {
		views = append(views, caseflow.ViewOf(ctx, s.artifacts, f))
	}

	return &CaseDetail{CaseRow: row, WorkflowNodes: nodes, Flows: views}, nil
}

func (s *CaseService) getCaseRow(ctx context.Context, id string) (CaseRow, error) {
	var r struct {
		ID        string
		Name      sql.NullString
		Type      sql.NullString
		CreatedBy sql.NullString
		State     string
		CreatedAt time.Time
		UpdatedAt time.Time
	}
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, type, created_by, state, created_at, updated_at FROM cases WHERE id = $1`, id,
	).Scan(&r.ID, &r.Name, &r.Type, &r.CreatedBy, &r.State, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CaseRow{}, ErrCaseNotFound
	}
	if err != nil {
		return CaseRow{}, err
	}
	return CaseRow{
		ID:        r.ID,
		Name:      r.Name.String,
		Type:      r.Type.String,
		CreatedBy: r.CreatedBy.String,
		State:     r.State,
		CreatedAt: r.CreatedAt.Format(time.RFC3339),
		UpdatedAt: r.UpdatedAt.Format(time.RFC3339),
	}, nil
}
