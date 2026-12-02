// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package caseflow

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/artifact/adapter/workflowdef"
	"github.com/OpenNSW/core/platform/catalog"
	workflow "github.com/OpenNSW/core/workflow"
)

var testCatalog = &catalog.Catalog{
	Roles:   map[string]string{"applicant": "Applicant", "agent": "Agent"},
	Clients: map[string]string{"intake": "INTAKE_CLIENT", "lab": "LAB_CLIENT"},
}

func TestConfigValidate(t *testing.T) {
	user := UserFlow{ID: "export", Label: "Export", Roles: []string{"applicant"}}
	client := ClientFlow{ID: "notice", Clients: []string{"intake"}}
	for name, tc := range map[string]struct {
		cfg     Config
		wantErr string
	}{
		"none":  {Config{}, ""},
		"valid": {Config{Users: UserFlows{Enabled: true, Workflows: []UserFlow{user}}, Clients: ClientFlows{Enabled: true, OUHandle: "office", Workflows: []ClientFlow{client}}}, ""},
		// A list that is off is still checked, so a mistake shows before it is turned on.
		"off but wrong":            {Config{Users: UserFlows{Workflows: []UserFlow{{ID: "export", Label: "Export"}}}}, "roles is required"},
		"user without id":          {Config{Users: UserFlows{Workflows: []UserFlow{{Label: "Export", Roles: []string{"applicant"}}}}}, "id is required"},
		"user without label":       {Config{Users: UserFlows{Workflows: []UserFlow{{ID: "export", Roles: []string{"applicant"}}}}}, "label is required"},
		"user role not in catalog": {Config{Users: UserFlows{Workflows: []UserFlow{{ID: "export", Label: "Export", Roles: []string{"officer"}}}}}, `roles names "officer"`},
		"user listed twice":        {Config{Users: UserFlows{Workflows: []UserFlow{user, user}}}, "listed twice"},
		"client without clients":   {Config{Clients: ClientFlows{OUHandle: "office", Workflows: []ClientFlow{{ID: "notice"}}}}, "clients is required"},
		"client not in catalog":    {Config{Clients: ClientFlows{OUHandle: "office", Workflows: []ClientFlow{{ID: "notice", Clients: []string{"office"}}}}}, `clients names "office"`},
		"client listed twice":      {Config{Clients: ClientFlows{OUHandle: "office", Workflows: []ClientFlow{client, client}}}, "listed twice"},
		"client flows without OU":  {Config{Clients: ClientFlows{Workflows: []ClientFlow{client}}}, "clients.ouHandle is required"},
		"case name mapped":         {Config{Clients: ClientFlows{CaseColumns: map[string]string{"name": "/applicant/name"}}}, ""},
		"unknown case column":      {Config{Clients: ClientFlows{CaseColumns: map[string]string{"state": "/flow"}}}, `caseColumns names "state"`},
		"case column without path": {Config{Clients: ClientFlows{CaseColumns: map[string]string{"name": ""}}}, "is not a JSON Pointer"},
		"case column dot path":     {Config{Clients: ClientFlows{CaseColumns: map[string]string{"name": "applicant.name"}}}, "is not a JSON Pointer"},
		"case column bad escape":   {Config{Clients: ClientFlows{CaseColumns: map[string]string{"name": "/applicant~2"}}}, "is not a JSON Pointer"},
		// The two lists are apart: a workflow may be in both.
		"in both lists": {Config{Users: UserFlows{Workflows: []UserFlow{{ID: "notice", Label: "Notice", Roles: []string{"agent"}}}}, Clients: ClientFlows{OUHandle: "office", Workflows: []ClientFlow{client}}}, ""},
	} {
		err := tc.cfg.Validate(testCatalog)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: err = %v, want none", name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.wantErr)
		}
	}
}

// Every listed workflow, in a list that is on or off, must be in the current manifest. A
// client flow's must have one task, read by roles the catalog defines.
func TestConfigCheckWorkflows(t *testing.T) {
	ctx := context.Background()
	cat := &catalog.Catalog{Roles: map[string]string{"reviewer": "Reviewer", "officer": "Officer"}}
	ok := Config{
		Users:   UserFlows{Enabled: true, Workflows: []UserFlow{{ID: "export"}}},
		Clients: ClientFlows{Workflows: []ClientFlow{{ID: "notice"}}},
	}
	if err := ok.CheckWorkflows(ctx, newArtifacts(), cat); err != nil {
		t.Errorf("listed workflows in the manifest: err = %v", err)
	}
	for name, tc := range map[string]struct {
		cfg     Config
		wantErr string
	}{
		"user flow not a workflow":   {Config{Users: UserFlows{Workflows: []UserFlow{{ID: "nope"}}}}, `users lists workflow "nope"`},
		"client flow not a workflow": {Config{Clients: ClientFlows{Workflows: []ClientFlow{{ID: "nope"}}}}, `clients lists workflow "nope"`},
		// legacy is only in manifest v1; v2 is current.
		"only in an older manifest": {Config{Users: UserFlows{Workflows: []UserFlow{{ID: "legacy"}}}}, `users lists workflow "legacy"`},
		// A user flow needs no task; a client flow does.
		"client flow without a task":  {Config{Clients: ClientFlows{Workflows: []ClientFlow{{ID: "export"}}}}, "has 0 tasks"},
		"client flow with two tasks":  {Config{Clients: ClientFlows{Workflows: []ClientFlow{{ID: "pair"}}}}, "has 2 tasks"},
		"client flow task unread":     {Config{Clients: ClientFlows{Workflows: []ClientFlow{{ID: "unread"}}}}, "has no read.roles"},
		"client flow role no catalog": {Config{Clients: ClientFlows{Workflows: []ClientFlow{{ID: "stranger"}}}}, `reads role "auditor"`},
	} {
		err := tc.cfg.CheckWorkflows(ctx, newArtifacts(), cat)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.wantErr)
			continue
		}
		// The message names the list as Config does, unprefixed, so the host can qualify it
		// with the section it keeps Config under.
		if msg := err.Error(); !strings.HasPrefix(msg, "users lists workflow") && !strings.HasPrefix(msg, "clients lists workflow") {
			t.Errorf("%s: err = %q, want it to start with the list's name", name, msg)
		}
	}
}

// A client flow's case is owned by the list's OU in the read.roles of the flow's one task,
// as the manifest version it is given holds them.
func TestClientFlowsOwner(t *testing.T) {
	ctx := context.Background()
	set := newArtifacts()
	load := func(version int, id string) (*artifact.Registry, workflow.WorkflowDefinition) {
		t.Helper()
		reg, err := set.Registry(ctx, version)
		if err != nil {
			t.Fatal(err)
		}
		def, err := workflowdef.Load(ctx, reg, id)
		if err != nil {
			t.Fatal(err)
		}
		return reg, def
	}
	list := ClientFlows{OUHandle: "office"}
	for version, roles := range map[int][]string{1: {"officer"}, 2: {"reviewer", "officer"}} {
		reg, def := load(version, "notice")
		got, err := list.Owner(ctx, reg, def)
		if want := (&Owner{OUHandle: "office", Roles: roles}); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("v%d: owner = %+v, err = %v; want %+v", version, got, err, want)
		}
	}
	for name, tc := range map[string]struct{ workflow, wantErr string }{
		"no task":             {"export", "has 0 tasks"},
		"two tasks":           {"pair", "has 2 tasks"},
		"task without read":   {"unread", "has no read.roles"},
		"task not in version": {"orphan", `failed to load task template "missing"`},
	} {
		reg, def := load(2, tc.workflow)
		if _, err := list.Owner(ctx, reg, def); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.wantErr)
		}
	}
}

func TestUserFlows(t *testing.T) {
	flows := UserFlows{Enabled: true, Workflows: []UserFlow{
		{ID: "both", Roles: []string{"applicant", "agent"}},
		{ID: "agent", Roles: []string{"agent"}},
	}}
	ids := func(fs []UserFlow) []string {
		var out []string
		for _, f := range fs {
			out = append(out, f.ID)
		}
		return strings.Fields(strings.Join(out, " "))
	}

	for name, tc := range map[string]struct {
		roles []string
		want  string
	}{
		"applicant": {[]string{"applicant"}, "both"},
		"agent":     {[]string{"agent"}, "both agent"},
		"both":      {[]string{"applicant", "agent"}, "both agent"},
		"no roles":  {nil, ""},
	} {
		if got := strings.Join(ids(flows.Startable(tc.roles)), " "); got != tc.want {
			t.Errorf("Startable(%s) = %q, want %q", name, got, tc.want)
		}
	}

	if _, ok := flows.Find("agent", []string{"applicant"}); ok {
		t.Error("Find of a flow listed for another role: want none")
	}
	if f, ok := flows.Find("agent", []string{"agent"}); !ok || f.ID != "agent" {
		t.Errorf("Find(agent) = %+v, %v; want it", f, ok)
	}
	off := flows
	off.Enabled = false
	if got := off.Startable([]string{"agent"}); len(got) != 0 {
		t.Errorf("Startable while off = %v, want none", got)
	}
}

func TestClientFlowsFind(t *testing.T) {
	flows := ClientFlows{Enabled: true, Workflows: []ClientFlow{{ID: "review", Clients: []string{"intake"}}}}
	if f, ok := flows.Find("review", "intake"); !ok || f.ID != "review" {
		t.Errorf("Find(review, intake) = %+v, %v; want it", f, ok)
	}
	for name, tc := range map[string]struct {
		flows      ClientFlows
		id, client string
	}{
		"another client": {flows, "review", "lab"},
		"not listed":     {flows, "other", "intake"},
		"list off":       {ClientFlows{Workflows: flows.Workflows}, "review", "intake"},
	} {
		if _, ok := tc.flows.Find(tc.id, tc.client); ok {
			t.Errorf("%s: want none", name)
		}
	}
}
