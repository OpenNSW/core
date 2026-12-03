// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package caseflow

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/artifact/adapter/workflowdef"
	"github.com/OpenNSW/core/artifact/testutil"
	workflow "github.com/OpenNSW/core/workflow"
)

// newArtifacts has two manifests; v2, the current one, points export at a new file, drops
// legacy, and has notice's task read by reviewer before officer, where v1 has it read by
// officer alone. Notice has one task. In v2, receipt has one too, pair has two, unread
// one whose template has no read.roles, stranger one read by a role the catalog lacks,
// and orphan one whose template the manifest lacks.
func newArtifacts() *artifact.Set {
	set, err := artifact.LoadSet(context.Background(), testutil.MemLoader{
		"export.json":         []byte(`{"id":"export","name":"Export v1","nodes":[],"edges":[]}`),
		"export_v2.json":      []byte(`{"id":"export","name":"Export v2","nodes":[],"edges":[]}`),
		"notice.json":         []byte(`{"id":"notice","nodes":[` + taskNode("review", "notice-review") + `],"edges":[]}`),
		"notice-review.json":  []byte(`{"id":"notice-review","read":{"roles":["officer"]}}`),
		"notice-review2.json": []byte(`{"id":"notice-review","read":{"roles":["reviewer","officer"]}}`),
		"receipt.json":        []byte(`{"id":"receipt","nodes":[` + taskNode("review", "notice-review") + `],"edges":[]}`),
		"legacy.json":         []byte(`{"id":"legacy","nodes":[],"edges":[]}`),
		"pair.json":           []byte(`{"id":"pair","nodes":[` + taskNode("a", "notice-review") + `,` + taskNode("b", "notice-review") + `],"edges":[]}`),
		"unread.json":         []byte(`{"id":"unread","nodes":[` + taskNode("look", "unread-look") + `],"edges":[]}`),
		"unread-look.json":    []byte(`{"id":"unread-look"}`),
		"stranger.json":       []byte(`{"id":"stranger","nodes":[` + taskNode("look", "stranger-look") + `],"edges":[]}`),
		"stranger-look.json":  []byte(`{"id":"stranger-look","read":{"roles":["officer","auditor"]}}`),
		"orphan.json":         []byte(`{"id":"orphan","nodes":[` + taskNode("look", "missing") + `],"edges":[]}`),
		"manifest_v1.json": []byte(`{"artifacts":[
			{"id":"export","kind":"workflow","path":"export.json"},
			{"id":"notice","kind":"workflow","path":"notice.json"},
			{"id":"notice-review","kind":"task_template","path":"notice-review.json"},
			{"id":"legacy","kind":"workflow","path":"legacy.json"}]}`),
		"manifest_v2.json": []byte(`{"artifacts":[
			{"id":"export","kind":"workflow","path":"export_v2.json"},
			{"id":"notice","kind":"workflow","path":"notice.json"},
			{"id":"notice-review","kind":"task_template","path":"notice-review2.json"},
			{"id":"receipt","kind":"workflow","path":"receipt.json"},
			{"id":"pair","kind":"workflow","path":"pair.json"},
			{"id":"unread","kind":"workflow","path":"unread.json"},
			{"id":"unread-look","kind":"task_template","path":"unread-look.json"},
			{"id":"stranger","kind":"workflow","path":"stranger.json"},
			{"id":"stranger-look","kind":"task_template","path":"stranger-look.json"},
			{"id":"orphan","kind":"workflow","path":"orphan.json"}]}`),
	})
	if err != nil {
		panic(err)
	}
	return set
}

// taskNode is a TASK node running templateID, as workflow JSON.
func taskNode(id, templateID string) string {
	return `{"id":"` + id + `","type":"TASK","task_template_id":"` + templateID + `"}`
}

// memRepo is an in-memory Repository with Record's first-sight semantics.
type memRepo struct {
	flows     map[string]*Flow
	owners    []string    // "case/role/ou" for each role, recorded with a new flow
	cases     []*CaseInfo // recorded with a new flow
	recordErr error
	completed []string
}

func newMemRepo(rows ...Flow) *memRepo {
	r := &memRepo{flows: map[string]*Flow{}}
	for i := range rows {
		f := rows[i]
		r.flows[f.WorkflowID] = &f
	}
	return r
}

func (r *memRepo) EnsureCase(context.Context, string) error { return nil }

func (r *memRepo) Record(_ context.Context, f Flow, owner *Owner, info *CaseInfo) error {
	if r.recordErr != nil {
		return r.recordErr
	}
	if _, ok := r.flows[f.WorkflowID]; !ok {
		f.Status = StatusStarting
		r.flows[f.WorkflowID] = &f
		if owner != nil {
			for _, role := range owner.Roles {
				r.owners = append(r.owners, f.CaseID+"/"+role+"/"+owner.OUHandle)
			}
		}
		if info != nil {
			r.cases = append(r.cases, info)
		}
	}
	return nil
}

func (r *memRepo) CaseAttributes(context.Context, string) (map[string]any, error) { return nil, nil }

func (r *memRepo) MarkStarted(_ context.Context, workflowID string) error {
	f, ok := r.flows[workflowID]
	if !ok {
		return ErrFlowNotFound
	}
	if f.Status == StatusStarting {
		f.Status = StatusStarted
	}
	return nil
}

func (r *memRepo) Get(_ context.Context, workflowID string) (*Flow, error) {
	f, ok := r.flows[workflowID]
	if !ok {
		return nil, ErrFlowNotFound
	}
	c := *f
	return &c, nil
}

func (r *memRepo) ListByCase(context.Context, string) ([]Flow, error) { return nil, nil }

func (r *memRepo) MarkCompleted(_ context.Context, workflowID string) (bool, error) {
	f, ok := r.flows[workflowID]
	if !ok {
		return false, nil
	}
	f.Status = StatusCompleted
	r.completed = append(r.completed, workflowID)
	return true, nil
}

type start struct {
	id   string
	def  workflow.WorkflowDefinition
	vars map[string]any
}

// startCapture records each workflow start.
type startCapture struct {
	workflow.Manager
	starts []start
	err    error
}

func (m *startCapture) StartWorkflow(_ context.Context, id string, def workflow.WorkflowDefinition, vars map[string]any) error {
	m.starts = append(m.starts, start{id: id, def: def, vars: vars})
	return m.err
}

func newService(t *testing.T, repo Repository, wm workflow.Manager) *Service {
	t.Helper()
	svc := NewService(repo, newArtifacts())
	if wm != nil {
		if err := svc.RegisterWorkflowManager(wm); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func TestStartFlowBuildsWorkflowID(t *testing.T) {
	repo, wm := newMemRepo(), &startCapture{}
	f, err := newService(t, repo, wm).StartFlow(context.Background(), StartRequest{CaseID: "C1", TemplateID: "export"})
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(f.WorkflowID, ":")
	if len(parts) != 3 || parts[0] != "C1" || parts[1] != "export" || parts[2] == "" {
		t.Errorf("workflow ID = %q, want C1:export:<uuid>", f.WorkflowID)
	}
	if f.Status != StatusStarted || repo.flows[f.WorkflowID].Status != StatusStarted {
		t.Errorf("status = %s, recorded %s; want STARTED", f.Status, repo.flows[f.WorkflowID].Status)
	}
	if len(wm.starts) != 1 || wm.starts[0].id != f.WorkflowID {
		t.Fatalf("starts = %+v, want one start of %q", wm.starts, f.WorkflowID)
	}
	if got := wm.starts[0].vars[workflow.VarCaseID]; got != "C1" {
		t.Errorf("%s = %v, want the case ID", workflow.VarCaseID, got)
	}
}

func TestStartFlowSeedsRecordedVariables(t *testing.T) {
	repo, wm := newMemRepo(), &startCapture{err: errors.New("engine down")}
	svc := newService(t, repo, wm)
	req := StartRequest{CaseID: "C1", TemplateID: "notice", WorkflowID: "C1:notice:ev1", Vars: map[string]any{"ref": "first"}}

	if _, err := svc.StartFlow(context.Background(), req); err == nil {
		t.Fatal("want the engine's error")
	}
	if repo.flows["C1:notice:ev1"].Status != StatusStarting {
		t.Fatalf("status after a failed start = %s, want STARTING", repo.flows["C1:notice:ev1"].Status)
	}

	// The retry carries different variables; the flow still starts with the first ones.
	wm.err = nil
	req.Vars = map[string]any{"ref": "second"}
	if _, err := svc.StartFlow(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(wm.starts) != 2 {
		t.Fatalf("started %d times, want 2", len(wm.starts))
	}
	for i, s := range wm.starts {
		if s.vars["ref"] != "first" {
			t.Errorf("start %d: ref = %v, want first", i, s.vars["ref"])
		}
	}
}

func TestStartFlowRepeat(t *testing.T) {
	recorded := func(status Status) Flow {
		return Flow{WorkflowID: "C1:notice:ev1", CaseID: "C1", TemplateID: "notice", Status: status}
	}
	// The workflow manager is nil: reaching the engine fails, so these also prove no
	// repeat starts a workflow.
	for name, tc := range map[string]struct {
		row  Flow
		req  StartRequest
		want error
	}{
		"different case":     {recorded(StatusStarted), StartRequest{CaseID: "C2", TemplateID: "notice", WorkflowID: "C1:notice:ev1"}, ErrConflict},
		"different template": {recorded(StatusStarted), StartRequest{CaseID: "C1", TemplateID: "export", WorkflowID: "C1:notice:ev1"}, ErrConflict},
		// The retry that could have started export under a notice row.
		"different template while starting": {recorded(StatusStarting), StartRequest{CaseID: "C1", TemplateID: "export", WorkflowID: "C1:notice:ev1"}, ErrConflict},
		"started":                           {recorded(StatusStarted), StartRequest{CaseID: "C1", TemplateID: "notice", WorkflowID: "C1:notice:ev1"}, nil},
		"completed":                         {recorded(StatusCompleted), StartRequest{CaseID: "C1", TemplateID: "notice", WorkflowID: "C1:notice:ev1"}, nil},
	} {
		got, err := newService(t, newMemRepo(tc.row), nil).StartFlow(context.Background(), tc.req)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
			continue
		}
		if tc.want == nil && (got == nil || got.Status != tc.row.Status) {
			t.Errorf("%s: got %+v, want the recorded row", name, got)
		}
	}
}

func TestStartFlowRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		req  StartRequest
		want error
	}{
		"unknown template": {StartRequest{CaseID: "C1", TemplateID: "nope"}, ErrUnknownTemplate},
		"no case":          {StartRequest{TemplateID: "export"}, ErrInvalidRequest},
		"slash in ID":      {StartRequest{CaseID: "C1", TemplateID: "export", WorkflowID: "C1/export/1"}, ErrInvalidRequest},
		"vars not JSON":    {StartRequest{CaseID: "C1", TemplateID: "export", Vars: map[string]any{"f": func() {}}}, ErrInvalidRequest},
	} {
		repo := newMemRepo()
		_, err := newService(t, repo, &startCapture{}).StartFlow(context.Background(), tc.req)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if len(repo.flows) != 0 {
			t.Errorf("%s: recorded %d flows, want none", name, len(repo.flows))
		}
	}
}

func TestStartFlowRecordsPayload(t *testing.T) {
	repo := newMemRepo()
	f, err := newService(t, repo, &startCapture{}).StartFlow(context.Background(),
		StartRequest{CaseID: "C1", TemplateID: "export", Vars: map[string]any{"n": 1}})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(repo.flows[f.WorkflowID].Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got["n"] != float64(1) {
		t.Errorf("payload = %s, want {\"n\":1}", repo.flows[f.WorkflowID].Payload)
	}
}

func TestCompletionHandler(t *testing.T) {
	repo := newMemRepo(Flow{WorkflowID: "W1", CaseID: "C1", TemplateID: "export", Status: StatusStarted})
	svc := newService(t, repo, nil)

	if err := svc.CompletionHandler("W1", nil); err != nil {
		t.Fatal(err)
	}
	if repo.flows["W1"].Status != StatusCompleted {
		t.Errorf("status = %s, want COMPLETED", repo.flows["W1"].Status)
	}
	if err := svc.CompletionHandler("unknown", nil); err == nil {
		t.Error("completion of an unrecorded workflow: want an error")
	}
}

// A new flow runs on the current manifest: it is recorded with it and started with it.
func TestStartFlowPinsTheCurrentManifestVersion(t *testing.T) {
	repo, wm := newMemRepo(), &startCapture{}
	f, err := newService(t, repo, wm).StartFlow(context.Background(), StartRequest{CaseID: "C1", TemplateID: "export"})
	if err != nil {
		t.Fatal(err)
	}
	if f.ManifestVersion != 2 || repo.flows[f.WorkflowID].ManifestVersion != 2 {
		t.Errorf("manifest version = %d, recorded %d; want 2", f.ManifestVersion, repo.flows[f.WorkflowID].ManifestVersion)
	}
	if got := wm.starts[0].vars[workflow.VarManifestVersion]; got != 2 {
		t.Errorf("%s = %v, want 2", workflow.VarManifestVersion, got)
	}
	if wm.starts[0].def.Name != "Export v2" {
		t.Errorf("started %q, want the v2 definition", wm.starts[0].def.Name)
	}
}

// A retry of a flow recorded before a deploy starts on the manifest it was recorded with.
func TestStartFlowRetryKeepsTheRecordedManifestVersion(t *testing.T) {
	repo := newMemRepo(Flow{WorkflowID: "C1:export:ev1", CaseID: "C1", TemplateID: "export", ManifestVersion: 1, Status: StatusStarting})
	wm := &startCapture{}
	f, err := newService(t, repo, wm).StartFlow(context.Background(), StartRequest{CaseID: "C1", TemplateID: "export", WorkflowID: "C1:export:ev1"})
	if err != nil {
		t.Fatal(err)
	}
	if f.ManifestVersion != 1 {
		t.Errorf("manifest version = %d, want the recorded 1", f.ManifestVersion)
	}
	if len(wm.starts) != 1 || wm.starts[0].def.Name != "Export v1" {
		t.Fatalf("starts = %+v, want one start of the v1 definition", wm.starts)
	}
	if got := wm.starts[0].vars[workflow.VarManifestVersion]; got != 1 {
		t.Errorf("%s = %v, want 1", workflow.VarManifestVersion, got)
	}
}

// A caller cannot pick the manifest version through the flow's variables.
func TestStartFlowOverridesAManifestVersionInVars(t *testing.T) {
	repo, wm := newMemRepo(), &startCapture{}
	_, err := newService(t, repo, wm).StartFlow(context.Background(), StartRequest{
		CaseID: "C1", TemplateID: "notice", Vars: map[string]any{workflow.VarManifestVersion: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := wm.starts[0].vars[workflow.VarManifestVersion]; got != 2 {
		t.Errorf("%s = %v, want the current 2", workflow.VarManifestVersion, got)
	}
}

// A retry of a flow recorded on a manifest that the current one dropped its template from
// still starts it, on the recorded version.
func TestStartFlowRetryOfATemplateTheCurrentManifestDropped(t *testing.T) {
	repo := newMemRepo(Flow{WorkflowID: "C1:legacy:ev1", CaseID: "C1", TemplateID: "legacy", ManifestVersion: 1, Status: StatusStarting})
	wm := &startCapture{}
	f, err := newService(t, repo, wm).StartFlow(context.Background(), StartRequest{CaseID: "C1", TemplateID: "legacy", WorkflowID: "C1:legacy:ev1"})
	if err != nil {
		t.Fatal(err)
	}
	if f.Status != StatusStarted || len(wm.starts) != 1 || wm.starts[0].def.ID != "legacy" {
		t.Fatalf("flow %+v, starts %+v; want legacy started", f, wm.starts)
	}

	// A new flow on that template is refused: the current manifest does not hold it.
	if _, err := newService(t, newMemRepo(), &startCapture{}).StartFlow(context.Background(), StartRequest{CaseID: "C1", TemplateID: "legacy"}); !errors.Is(err, ErrUnknownTemplate) {
		t.Fatalf("new flow on a dropped template: err = %v, want ErrUnknownTemplate", err)
	}
}

// A new flow records the owner its OwnerOf names. OwnerOf is given the flow's definition and
// the artifacts of the version the flow runs on: v2, the current one.
func TestStartFlowRecordsItsOwner(t *testing.T) {
	repo := newMemRepo()
	ownerOf := func(ctx context.Context, reg *artifact.Registry, def workflow.WorkflowDefinition) (*Owner, error) {
		export, err := workflowdef.Load(ctx, reg, "export")
		if err != nil {
			return nil, err
		}
		if def.ID != "notice" || export.Name != "Export v2" {
			t.Errorf("owner asked for %q with %q, want notice with Export v2", def.ID, export.Name)
		}
		return &Owner{OUHandle: "office", Roles: []string{"reviewer", "officer"}}, nil
	}
	if _, err := newService(t, repo, &startCapture{}).StartFlow(context.Background(),
		StartRequest{CaseID: "C1", TemplateID: "notice", Owner: ownerOf}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"C1/reviewer/office", "C1/officer/office"}; !reflect.DeepEqual(repo.owners, want) {
		t.Errorf("owners = %v, want %v", repo.owners, want)
	}
}

// Without an owner nothing is owned.
func TestStartFlowWithoutAnOwner(t *testing.T) {
	repo := newMemRepo()
	if _, err := newService(t, repo, &startCapture{}).StartFlow(context.Background(),
		StartRequest{CaseID: "C1", TemplateID: "export"}); err != nil {
		t.Fatal(err)
	}
	if len(repo.owners) != 0 {
		t.Errorf("owners = %v, want none", repo.owners)
	}
}

// A retry of a recorded flow neither asks for nor records an owner: it was recorded with
// the flow.
func TestStartFlowRetryRecordsNoOwner(t *testing.T) {
	repo := newMemRepo(Flow{WorkflowID: "C1:notice:ev1", CaseID: "C1", TemplateID: "notice", ManifestVersion: 1, Status: StatusStarting})
	asked := false
	ownerOf := func(context.Context, *artifact.Registry, workflow.WorkflowDefinition) (*Owner, error) {
		asked = true
		return &Owner{OUHandle: "office", Roles: []string{"officer"}}, nil
	}
	if _, err := newService(t, repo, &startCapture{}).StartFlow(context.Background(),
		StartRequest{CaseID: "C1", TemplateID: "notice", WorkflowID: "C1:notice:ev1", Owner: ownerOf}); err != nil {
		t.Fatal(err)
	}
	if asked || len(repo.owners) != 0 {
		t.Errorf("asked = %v, owners = %v, want neither", asked, repo.owners)
	}
}

// A flow whose owner can't be named is refused before anything is recorded or started.
func TestStartFlowRefusedWhenItsOwnerFails(t *testing.T) {
	repo, wm := newMemRepo(), &startCapture{}
	errNoOwner := errors.New("no owner")
	ownerOf := func(context.Context, *artifact.Registry, workflow.WorkflowDefinition) (*Owner, error) {
		return nil, errNoOwner
	}
	_, err := newService(t, repo, wm).StartFlow(context.Background(), StartRequest{CaseID: "C1", TemplateID: "notice", Owner: ownerOf})
	if !errors.Is(err, errNoOwner) {
		t.Errorf("err = %v, want %v", err, errNoOwner)
	}
	if len(repo.flows) != 0 || len(wm.starts) != 0 {
		t.Errorf("recorded %d flows and started %d, want none", len(repo.flows), len(wm.starts))
	}
}
