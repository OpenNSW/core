// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package caseflow

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	workflow "github.com/OpenNSW/core/workflow"

	"github.com/OpenNSW/core/platform/authn"
)

// clientFlows lists notice for intake, in the office OU. Its task reads reviewer, then officer.
var clientFlows = ClientFlows{Enabled: true, OUHandle: "office", Workflows: []ClientFlow{{ID: "notice", Clients: []string{"intake"}}}}

// noticeOwners are the case_parties rows a notice flow on C1 records: the office OU in each
// role its task reads.
var noticeOwners = []string{"C1/reviewer/office", "C1/officer/office"}

// testMaxRequestBytes is the start body limit the tests' handlers are built with.
const testMaxRequestBytes = 1 << 20

// catalogClients is the catalog's Clients map: intake calls as INTAKE_CLIENT.
var catalogClients = map[string]string{"intake": "INTAKE_CLIENT", "lab": "LAB_CLIENT"}

// testVarNames are the names the tests' handlers give a client flow's variables.
var testVarNames = VarNames{FlowID: "flowRef", WorkflowID: "flowKind", CaseID: "caseRef", Input: "payload", CallbackToken: "replyToken", PriorFlowID: "priorRef"}

// mustClientHandler builds a handler for list over flows, with the catalog's clients and
// testVarNames.
func mustClientHandler(t *testing.T, flows *Service, list ClientFlows, maxRequestBytes int64) *ClientHandler {
	t.Helper()
	h, err := NewClientHandler(flows, list, catalogClients, maxRequestBytes, WithVarNames(testVarNames))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func newClientHandler(t *testing.T, list ClientFlows) (*ClientHandler, *memRepo, *startCapture) {
	t.Helper()
	repo, wm := newMemRepo(), &startCapture{}
	return mustClientHandler(t, newService(t, repo, wm), list, testMaxRequestBytes), repo, wm
}

// post sends body to the route for case C1, as p (unauthenticated when nil).
func post(h *ClientHandler, p *authn.Principal, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/internal/cases/C1/flows", strings.NewReader(body))
	r.SetPathValue("caseId", "C1")
	if p != nil {
		r = r.WithContext(authn.ContextWithPrincipal(r.Context(), p))
	}
	rec := httptest.NewRecorder()
	h.HandleStart(rec, r)
	return rec
}

var intake = &authn.Principal{Kind: authn.KindClient, ClientID: "INTAKE_CLIENT"}

const startBody = `{"workflowId":"notice","flowId":"task-1","input":{"hs":"0801"},"callbackToken":"tok-1"}`

func TestClientHandlerStartsTheFlow(t *testing.T) {
	h, repo, wm := newClientHandler(t, clientFlows)
	rec := post(h, intake, startBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	var f Flow
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil || f.WorkflowID != "task-1" || f.CaseID != "C1" || f.TemplateID != "notice" {
		t.Fatalf("flow = %+v, err = %v", f, err)
	}
	if _, ok := repo.flows["task-1"]; !ok {
		t.Error("flow task-1 was not recorded")
	}
	if len(wm.starts) != 1 || wm.starts[0].id != "task-1" {
		t.Fatalf("starts = %+v", wm.starts)
	}
	// Each variable is under the handler's name for it.
	vars := wm.starts[0].vars
	for name, want := range map[string]any{"flowRef": "task-1", "flowKind": "notice", "caseRef": "C1", "replyToken": "tok-1"} {
		if vars[name] != want {
			t.Errorf("vars[%q] = %v, want %v", name, vars[name], want)
		}
	}
	if n, ok := vars["payload"].(map[string]any); !ok || n["hs"] != "0801" {
		t.Errorf("payload = %v, want the input", vars["payload"])
	}
	if !reflect.DeepEqual(repo.owners, noticeOwners) {
		t.Errorf("owners = %v, want %v", repo.owners, noticeOwners)
	}
}

// The request's attributes are stored with the flow, and caseColumns fills the case's
// name from them.
func TestClientHandlerRecordsTheCaseAttributes(t *testing.T) {
	list := clientFlows
	list.CaseColumns = map[string]string{CaseColumnName: "/applicant/name"}
	// cases.name holds 255 characters, which a multibyte name passes at twice the bytes.
	atLimit, tooLong := strings.Repeat("é", maxCaseNameLength), strings.Repeat("a", maxCaseNameLength+1)
	for name, tc := range map[string]struct {
		attributes string
		wantName   string
	}{
		"name mapped":     {`{"applicant":{"name":" Acme Ltd "}}`, "Acme Ltd"},
		"no such value":   {`{"flow":"EXPORT"}`, ""},
		"not a string":    {`{"applicant":{"name":7}}`, ""},
		"not an object":   {`{"applicant":"Acme Ltd"}`, ""},
		"blank":           {`{"applicant":{"name":"  "}}`, ""},
		"unmapped stored": {`{"applicant":{"name":"Acme Ltd"},"destination":"MY"}`, "Acme Ltd"},
		"at the limit":    {`{"applicant":{"name":"` + atLimit + `"}}`, atLimit},
		"too long":        {`{"applicant":{"name":"` + tooLong + `"}}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, repo, _ := newClientHandler(t, list)
			body := `{"workflowId":"notice","flowId":"task-1","attributes":` + tc.attributes + `}`
			if rec := post(h, intake, body); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
			}
			if len(repo.cases) != 1 {
				t.Fatalf("case info = %v, want one", repo.cases)
			}
			var want map[string]any
			if err := json.Unmarshal([]byte(tc.attributes), &want); err != nil {
				t.Fatal(err)
			}
			if got := repo.cases[0]; !reflect.DeepEqual(got.Attributes, want) || got.Name != tc.wantName {
				t.Errorf("case info = %+v, want attributes %v and name %q", got, want, tc.wantName)
			}
		})
	}
}

// Without caseColumns the attributes are stored and no column is filled; without
// attributes nothing is written to the case.
func TestClientHandlerCaseAttributesUnmapped(t *testing.T) {
	h, repo, _ := newClientHandler(t, clientFlows)
	if rec := post(h, intake, `{"workflowId":"notice","flowId":"task-1","attributes":{"applicant":{"name":"Acme Ltd"}}}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if len(repo.cases) != 1 || repo.cases[0].Name != "" || repo.cases[0].Attributes == nil {
		t.Errorf("case info = %v, want the attributes and no name", repo.cases)
	}

	h, repo, _ = newClientHandler(t, clientFlows)
	if rec := post(h, intake, startBody); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if len(repo.cases) != 0 {
		t.Errorf("case info = %v, want none", repo.cases)
	}
}

// No callback token, no variable: a workflow that calls back by it fails at the start.
func TestClientHandlerWithoutCallbackToken(t *testing.T) {
	h, _, wm := newClientHandler(t, clientFlows)
	if rec := post(h, intake, `{"workflowId":"notice","flowId":"task-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if _, ok := wm.starts[0].vars[testVarNames.CallbackToken]; ok {
		t.Error("callbackToken seeded without one in the request")
	}
}

// The request's priorFlowId is saved with the flow's variables, unless it sent none or
// the handler names no variable for it.
func TestClientHandlerSavesPriorFlowID(t *testing.T) {
	body := `{"workflowId":"notice","flowId":"task-1-notice","priorFlowId":"task-1"}`
	payload := func(repo *memRepo) map[string]any {
		t.Helper()
		var vars map[string]any
		if err := json.Unmarshal(repo.flows["task-1-notice"].Payload, &vars); err != nil {
			t.Fatal(err)
		}
		return vars
	}
	t.Run("saved", func(t *testing.T) {
		h, repo, wm := newClientHandler(t, clientFlows)
		if rec := post(h, intake, body); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		if got := wm.starts[0].vars[testVarNames.PriorFlowID]; got != "task-1" {
			t.Errorf("started with %s = %v, want task-1", testVarNames.PriorFlowID, got)
		}
		if got := payload(repo)[testVarNames.PriorFlowID]; got != "task-1" {
			t.Errorf("saved %s = %v, want task-1", testVarNames.PriorFlowID, got)
		}
	})
	t.Run("not sent", func(t *testing.T) {
		h, repo, _ := newClientHandler(t, clientFlows)
		if rec := post(h, intake, `{"workflowId":"notice","flowId":"task-1-notice"}`); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		if got, ok := payload(repo)[testVarNames.PriorFlowID]; ok {
			t.Errorf("saved %s = %v without one in the request", testVarNames.PriorFlowID, got)
		}
	})
	t.Run("no variable named", func(t *testing.T) {
		names := testVarNames
		names.PriorFlowID = ""
		repo, wm := newMemRepo(), &startCapture{}
		h, err := NewClientHandler(newService(t, repo, wm), clientFlows, catalogClients, testMaxRequestBytes, WithVarNames(names))
		if err != nil {
			t.Fatal(err)
		}
		if rec := post(h, intake, body); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		if _, ok := payload(repo)[""]; ok || len(payload(repo)) != 4 {
			t.Errorf("saved %v, want only the four required variables", payload(repo))
		}
	})
}

// A repeat of the same request is answered from the recorded flow, which has its owner.
func TestClientHandlerRepeat(t *testing.T) {
	h, repo, wm := newClientHandler(t, clientFlows)
	for range 2 {
		if rec := post(h, intake, startBody); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
	}
	if len(wm.starts) != 1 {
		t.Errorf("starts = %d, want 1", len(wm.starts))
	}
	if !reflect.DeepEqual(repo.owners, noticeOwners) {
		t.Errorf("owners = %v, want the %v recorded with the flow", repo.owners, noticeOwners)
	}
}

// A flow the caller may not start is 404, as one that does not exist, and starts nothing.
func TestClientHandlerRefuses(t *testing.T) {
	off := clientFlows
	off.Enabled = false
	for name, tc := range map[string]struct {
		list ClientFlows
		p    *authn.Principal
		body string
	}{
		"list off":        {off, intake, startBody},
		"not listed":      {clientFlows, intake, `{"workflowId":"export","flowId":"task-1"}`},
		"another client":  {clientFlows, &authn.Principal{Kind: authn.KindClient, ClientID: "LAB_CLIENT"}, startBody},
		"unknown client":  {clientFlows, &authn.Principal{Kind: authn.KindClient, ClientID: "SOMEONE"}, startBody},
		"a user":          {clientFlows, &authn.Principal{Kind: authn.KindUser, OUHandle: "office", Roles: []string{"Officer"}}, startBody},
		"unauthenticated": {clientFlows, nil, startBody},
	} {
		t.Run(name, func(t *testing.T) {
			h, repo, wm := newClientHandler(t, tc.list)
			if rec := post(h, tc.p, tc.body); rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404", rec.Code)
			}
			if len(wm.starts) != 0 || len(repo.owners) != 0 {
				t.Errorf("starts = %v, owners = %v, want none", wm.starts, repo.owners)
			}
		})
	}
}

func TestClientHandlerBadRequests(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":        `{`,
		"no workflowId":   `{"flowId":"task-1"}`,
		"no flowId":       `{"workflowId":"notice"}`,
		"slash in flowId": `{"workflowId":"notice","flowId":"a/b"}`,
		"bad attributes":  `{"workflowId":"notice","flowId":"task-1","attributes":["Acme Ltd"]}`,
		"empty":           ``,
	} {
		t.Run(name, func(t *testing.T) {
			h, _, wm := newClientHandler(t, clientFlows)
			if rec := post(h, intake, body); rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if len(wm.starts) != 0 {
				t.Errorf("starts = %v, want none", wm.starts)
			}
		})
	}
}

// A start request with a field it does not declare, or anything after the JSON value, still
// starts the flow: those are ignored, as they always were.
func TestClientHandlerIgnoresUnknownFieldsAndTrailingData(t *testing.T) {
	for name, body := range map[string]string{
		"unknown field": `{"workflowId":"notice","flowId":"task-1","template":"notice"}`,
		"trailing data": `{"workflowId":"notice","flowId":"task-1"}{"workflowId":"notice"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, _, wm := newClientHandler(t, clientFlows)
			if rec := post(h, intake, body); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
			}
			if len(wm.starts) != 1 {
				t.Errorf("starts = %v, want one", wm.starts)
			}
		})
	}
}

// Without WithVarNames, a client flow's variables are under DefaultVarNames.
func TestClientHandlerDefaultVarNames(t *testing.T) {
	repo, wm := newMemRepo(), &startCapture{}
	h, err := NewClientHandler(newService(t, repo, wm), clientFlows, catalogClients, testMaxRequestBytes)
	if err != nil {
		t.Fatal(err)
	}
	if rec := post(h, intake, startBody); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if len(wm.starts) != 1 {
		t.Fatalf("starts = %+v, want one", wm.starts)
	}
	vars := wm.starts[0].vars
	for name, want := range map[string]any{"flowId": "task-1", "workflowId": "notice", "caseId": "C1", "callbackToken": "tok-1"} {
		if vars[name] != want {
			t.Errorf("vars[%q] = %v, want %v", name, vars[name], want)
		}
	}
	if _, ok := vars["input"].(map[string]any); !ok {
		t.Errorf("input = %v, want the input", vars["input"])
	}
}

// Each variable is named after the start request field, or path parameter, it holds.
func TestDefaultVarNames(t *testing.T) {
	want := VarNames{FlowID: "flowId", WorkflowID: "workflowId", CaseID: "caseId", Input: "input", CallbackToken: "callbackToken", PriorFlowID: "priorFlowId"}
	if DefaultVarNames != want {
		t.Errorf("DefaultVarNames = %+v, want %+v", DefaultVarNames, want)
	}
}

// WithVarNames may not name a variable blank, give two variables one name, or start a name
// with "_".
func TestNewClientHandlerChecksVarNames(t *testing.T) {
	with := func(set func(*VarNames)) VarNames {
		n := testVarNames
		set(&n)
		return n
	}
	refused := map[string]VarNames{
		"blank flow ID":        with(func(n *VarNames) { n.FlowID = "" }),
		"spaces workflow ID":   with(func(n *VarNames) { n.WorkflowID = "   " }),
		"blank case ID":        with(func(n *VarNames) { n.CaseID = "" }),
		"blank input":          with(func(n *VarNames) { n.Input = "" }),
		"blank callback token": with(func(n *VarNames) { n.CallbackToken = "" }),
		"case ID as flow ID":   with(func(n *VarNames) { n.CaseID = n.FlowID }),
		"input as callback":    with(func(n *VarNames) { n.Input = n.CallbackToken }),
		"underscore":           with(func(n *VarNames) { n.Input = "_anything" }),
		"spaces prior flow ID": with(func(n *VarNames) { n.PriorFlowID = "   " }),
		"prior as flow ID":     with(func(n *VarNames) { n.PriorFlowID = n.FlowID }),
		"underscore prior":     with(func(n *VarNames) { n.PriorFlowID = "_prior" }),
	}
	for _, name := range []string{
		workflow.VarCaseID, workflow.VarManifestVersion, workflow.VarSplitNodeID,
		workflow.VarParentWorkflowID, workflow.VarBranchID,
	} {
		refused["engine's "+name] = with(func(n *VarNames) { n.CaseID = name })
	}
	for label, names := range refused {
		repo, wm := newMemRepo(), &startCapture{}
		if h, err := NewClientHandler(newService(t, repo, wm), clientFlows, catalogClients, testMaxRequestBytes, WithVarNames(names)); err == nil || h != nil {
			t.Errorf("%s: NewClientHandler(%+v) = %v, %v; want an error", label, names, h, err)
		}
	}
	for _, names := range []VarNames{DefaultVarNames, testVarNames, with(func(n *VarNames) { n.CaseID = "case_id" }), with(func(n *VarNames) { n.PriorFlowID = "" })} {
		repo, wm := newMemRepo(), &startCapture{}
		if _, err := NewClientHandler(newService(t, repo, wm), clientFlows, catalogClients, testMaxRequestBytes, WithVarNames(names)); err != nil {
			t.Errorf("NewClientHandler(%+v): %v", names, err)
		}
	}
}

// clientVars puts each value under the name it is given, and leaves the callback token out
// when the caller sent none.
func TestClientVars(t *testing.T) {
	req := ClientStartRequest{WorkflowID: "notice", FlowID: "task-1", Input: json.RawMessage(`{"hs":"0801"}`)}
	for _, names := range []VarNames{DefaultVarNames, testVarNames} {
		vars, err := clientVars(names, "C1", req)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]any{names.FlowID: "task-1", names.WorkflowID: "notice", names.CaseID: "C1", names.Input: map[string]any{"hs": "0801"}}
		if !reflect.DeepEqual(vars, want) {
			t.Errorf("clientVars(%+v) = %v, want %v", names, vars, want)
		}
	}
	if _, err := clientVars(testVarNames, "C1", ClientStartRequest{Input: json.RawMessage(`{`)}); err == nil {
		t.Error("clientVars with malformed input: want an error")
	}
}

// A start body over the handler's limit is refused before any flow starts; one at the limit
// starts it.
func TestClientHandlerLimitsBody(t *testing.T) {
	t.Run("over the limit", func(t *testing.T) {
		repo, wm := newMemRepo(), &startCapture{}
		h := mustClientHandler(t, newService(t, repo, wm), clientFlows, int64(len(startBody))-1)
		rec := post(h, intake, startBody)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
		if len(wm.starts) != 0 {
			t.Errorf("starts = %v, want none", wm.starts)
		}
	})
	t.Run("at the limit", func(t *testing.T) {
		repo, wm := newMemRepo(), &startCapture{}
		h := mustClientHandler(t, newService(t, repo, wm), clientFlows, int64(len(startBody)))
		if rec := post(h, intake, startBody); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
	})
}

// A flow ID already started on another case is a conflict, and records no owner.
func TestClientHandlerConflict(t *testing.T) {
	repo, wm := newMemRepo(Flow{WorkflowID: "task-1", CaseID: "C2", TemplateID: "notice", Status: StatusStarted, ManifestVersion: 2}), &startCapture{}
	h := mustClientHandler(t, newService(t, repo, wm), clientFlows, testMaxRequestBytes)
	if rec := post(h, intake, startBody); rec.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", rec.Code)
	}
	if len(repo.owners) != 0 {
		t.Errorf("owners = %v, want none", repo.owners)
	}
}

// One caller task starts two workflows on the same case, each under a flow ID of its own
// (the task's ID and the workflow), as a dispatching side does for a payment check and
// then the officer's review. Both start, and a repeat of either starts nothing more.
func TestClientHandlerTwoWorkflowsFromOneTask(t *testing.T) {
	list := clientFlows
	list.Workflows = []ClientFlow{{ID: "notice", Clients: []string{"intake"}}, {ID: "receipt", Clients: []string{"intake"}}}
	h, repo, wm := newClientHandler(t, list)
	bodies := []string{
		`{"workflowId":"notice","flowId":"task-1-notice","callbackToken":"tok-1"}`,
		`{"workflowId":"receipt","flowId":"task-1-receipt","callbackToken":"tok-2"}`,
	}
	for _, body := range append(bodies, bodies...) {
		if rec := post(h, intake, body); rec.Code != http.StatusOK {
			t.Fatalf("status = %d for %s, body %s", rec.Code, body, rec.Body)
		}
	}
	for id, template := range map[string]string{"task-1-notice": "notice", "task-1-receipt": "receipt"} {
		if f, ok := repo.flows[id]; !ok || f.TemplateID != template {
			t.Errorf("flow %s = %+v, want one recorded for %s", id, f, template)
		}
	}
	if len(wm.starts) != 2 || wm.starts[0].id != "task-1-notice" || wm.starts[1].id != "task-1-receipt" {
		t.Errorf("starts = %v, want task-1-notice then task-1-receipt", wm.starts)
	}
}

// A dispatch started before the dispatching side added the workflow to the flow ID (flow
// "task-1") and retried after it ("task-1-notice", priorFlowId "task-1") resumes the flow
// it started. A prior flow for another workflow or case is not that flow, and neither is
// one the request does not name, so a new one starts under the new ID.
func TestClientHandlerPriorFlowID(t *testing.T) {
	list := clientFlows
	list.Workflows = []ClientFlow{{ID: "notice", Clients: []string{"intake"}}, {ID: "receipt", Clients: []string{"intake"}}}
	prior := func(caseID, template string, status Status) Flow {
		return Flow{WorkflowID: "task-1", CaseID: caseID, TemplateID: template, Status: status, ManifestVersion: 2}
	}
	for name, tc := range map[string]struct {
		prior      Flow
		body       string
		wantFlow   string   // the flow the response names
		wantStarts []string // the workflows started
	}{
		"retry of a started prior flow": {
			prior: prior("C1", "notice", StatusStarted), body: `{"workflowId":"notice","flowId":"task-1-notice","priorFlowId":"task-1"}`,
			wantFlow: "task-1",
		},
		"retry of a prior flow that failed to start": {
			prior: prior("C1", "notice", StatusStarting), body: `{"workflowId":"notice","flowId":"task-1-notice","priorFlowId":"task-1"}`,
			wantFlow: "task-1", wantStarts: []string{"task-1"},
		},
		"another workflow from the same task": {
			prior: prior("C1", "notice", StatusStarted), body: `{"workflowId":"receipt","flowId":"task-1-receipt","priorFlowId":"task-1"}`,
			wantFlow: "task-1-receipt", wantStarts: []string{"task-1-receipt"},
		},
		"prior flow on another case": {
			prior: prior("C2", "notice", StatusStarted), body: `{"workflowId":"notice","flowId":"task-1-notice","priorFlowId":"task-1"}`,
			wantFlow: "task-1-notice", wantStarts: []string{"task-1-notice"},
		},
		"no priorFlowId": {
			prior: prior("C1", "notice", StatusStarted), body: `{"workflowId":"notice","flowId":"task-1-notice"}`,
			wantFlow: "task-1-notice", wantStarts: []string{"task-1-notice"},
		},
		"priorFlowId names no flow": {
			prior: prior("C1", "notice", StatusStarted), body: `{"workflowId":"notice","flowId":"task-2-notice","priorFlowId":"task-2"}`,
			wantFlow: "task-2-notice", wantStarts: []string{"task-2-notice"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, wm := newMemRepo(tc.prior), &startCapture{}
			h := mustClientHandler(t, newService(t, repo, wm), list, testMaxRequestBytes)
			for range 2 { // a repeat changes nothing
				rec := post(h, intake, tc.body)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
				}
				var f Flow
				if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil || f.WorkflowID != tc.wantFlow {
					t.Fatalf("flow = %+v, err = %v, want %s", f, err, tc.wantFlow)
				}
			}
			var started []string
			for _, s := range wm.starts {
				started = append(started, s.id)
			}
			if !reflect.DeepEqual(started, tc.wantStarts) {
				t.Errorf("starts = %v, want %v", started, tc.wantStarts)
			}
			if tc.wantFlow == "task-1" && len(repo.flows) != 1 {
				t.Errorf("flows = %v, want only the prior one", repo.flows)
			}
		})
	}
}

// A failed start leaves the flow recorded with its owner, so the caller's retry starts it.
// A failed record starts nothing.
func TestClientHandlerFailures(t *testing.T) {
	t.Run("start fails", func(t *testing.T) {
		repo, wm := newMemRepo(), &startCapture{err: errors.New("temporal down")}
		h := mustClientHandler(t, newService(t, repo, wm), clientFlows, testMaxRequestBytes)
		if rec := post(h, intake, startBody); rec.Code != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", rec.Code)
		}
		wm.err = nil
		if rec := post(h, intake, startBody); rec.Code != http.StatusOK {
			t.Fatalf("retry status = %d, body %s", rec.Code, rec.Body)
		}
		if repo.flows["task-1"].Status != StatusStarted || !reflect.DeepEqual(repo.owners, noticeOwners) {
			t.Errorf("flow = %+v, owners = %v, want started and owned as %v", repo.flows["task-1"], repo.owners, noticeOwners)
		}
	})
	t.Run("record fails", func(t *testing.T) {
		repo, wm := newMemRepo(), &startCapture{}
		repo.recordErr = errors.New("db down")
		h := mustClientHandler(t, newService(t, repo, wm), clientFlows, testMaxRequestBytes)
		if rec := post(h, intake, startBody); rec.Code != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", rec.Code)
		}
		if len(wm.starts) != 0 || len(repo.owners) != 0 {
			t.Errorf("starts = %v, owners = %v, want none", wm.starts, repo.owners)
		}
	})
}
