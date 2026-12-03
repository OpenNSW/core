// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/artifact/testutil"
	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/platform/audit"
	"github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/payloadschema"
	"github.com/OpenNSW/core/platform/storage/fileaccess"
	"github.com/OpenNSW/core/platform/taskauthz"
	"github.com/OpenNSW/core/taskflow/callbacktoken"
	"github.com/OpenNSW/core/taskflow/orchestrator"
	"github.com/OpenNSW/core/taskflow/renderconfig"
	"github.com/OpenNSW/core/taskflow/renderer/zoneview"
	"github.com/OpenNSW/core/taskflow/store"
	"github.com/OpenNSW/core/uiprojector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// encodedEnvelope is encoding/json's encoding of a decoded {command, payload} envelope.
func encodedEnvelope(command string, payload map[string]any) string {
	raw, err := json.Marshal(completeTaskStepRequest{Command: command, Payload: payload})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// assertAuditDigest checks that message is the size and SHA-256 of encoded,
// computed here from those bytes.
func assertAuditDigest(t *testing.T, message json.RawMessage, encoded string) {
	t.Helper()
	sum := sha256.Sum256([]byte(encoded))
	var got map[string]any
	require.NoError(t, json.Unmarshal(message, &got))
	assert.Equal(t, map[string]any{
		"bytes":  float64(len(encoded)),
		"sha256": hex.EncodeToString(sum[:]),
	}, got)
	assert.NotContains(t, string(message), "payload")
}

func TestNewHTTPHandler_SetsMaxRequestBytes(t *testing.T) {
	for _, v := range []int64{1024, 0, -1, -33554432} {
		handler := NewHTTPHandler(nil, nil, nil, taskauthz.Catalog{}, nil, nil, nil, nil, v)
		if handler.MaxRequestBytes != v {
			t.Errorf("MaxRequestBytes = %d, want %d", handler.MaxRequestBytes, v)
		}
	}
}

func TestHandleCompleteTaskStep_RejectsOversizedBody(t *testing.T) {
	handler := &HTTPHandler{MaxRequestBytes: 8, Store: pendingFileTask(), CanAct: mayAct}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1", strings.NewReader(`{"command":"approve","payload":{"key":"value"}}`))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-1")
	req = asCaller(req, userPrincipal("bob"))
	recorder := httptest.NewRecorder()

	handler.HandleCompleteTaskStep(recorder, req)

	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), httputil.MsgBodyTooLarge) {
		t.Fatalf("expected error body to mention %q, got %s", httputil.MsgBodyTooLarge, recorder.Body.String())
	}
}

func TestHandleCompleteTaskStep_RejectsTrailingDataAfterJSON(t *testing.T) {
	handler := &HTTPHandler{MaxRequestBytes: 1024, Store: pendingFileTask(), CanAct: mayAct}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1", strings.NewReader(`{"command":"approve","payload":{"key":"value"}}{"command":"escalate"}`))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-1")
	req = asCaller(req, userPrincipal("bob"))
	recorder := httptest.NewRecorder()

	handler.HandleCompleteTaskStep(recorder, req)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), httputil.MsgInvalidBody) {
		t.Fatalf("expected error body to mention %q, got %s", httputil.MsgInvalidBody, recorder.Body.String())
	}
}

// The envelope ignores a field it does not declare and reads an empty body as an empty
// envelope; anything after the JSON value, malformed JSON, the reserved key and a body over
// the limit are refused. The size and hash are of the JSON value whenever it decoded, also
// when what follows it is refused, and there are none when the value itself is refused or
// the body is empty.
func TestDecodeEnvelope(t *testing.T) {
	const limit = 64
	tests := map[string]struct {
		body        string
		wantCommand string
		wantStatus  int
		// wantDigest is the encoded envelope the size and hash are of; empty for none.
		wantDigest string
	}{
		"envelope":       {body: `{"command":"approve","payload":{"key":"value"}}`, wantCommand: "approve", wantDigest: encodedEnvelope("approve", map[string]any{"key": "value"})},
		"unknown field":  {body: `{"command":"approve","payload":{},"note":"x"}`, wantCommand: "approve", wantDigest: encodedEnvelope("approve", map[string]any{})},
		"empty body":     {body: ``},
		"at the limit":   {body: `{"command":"approve","payload":{"key":"` + strings.Repeat("v", limit-42) + `"}}`, wantCommand: "approve", wantDigest: encodedEnvelope("approve", map[string]any{"key": strings.Repeat("v", limit-42)})},
		"over the limit": {body: `{"command":"approve","payload":{"key":"` + strings.Repeat("v", limit-41) + `"}}`, wantStatus: http.StatusRequestEntityTooLarge},
		"trailing data":  {body: `{"command":"approve"}{"command":"escalate"}`, wantStatus: http.StatusBadRequest, wantDigest: encodedEnvelope("approve", nil)},
		"trailing data over the limit": {
			body:       `{"command":"approve"} {"command":"` + strings.Repeat("e", limit) + `"}`,
			wantStatus: http.StatusRequestEntityTooLarge,
			wantDigest: encodedEnvelope("approve", nil),
		},
		"malformed":    {body: `{"command":`, wantStatus: http.StatusBadRequest},
		"wrong type":   {body: `{"command":"approve","payload":"x"}`, wantStatus: http.StatusBadRequest},
		"reserved key": {body: `{"command":"approve","payload":{"__command":"escalate"}}`, wantStatus: http.StatusBadRequest, wantDigest: encodedEnvelope("approve", map[string]any{"__command": "escalate"})},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client, capture := audit.NewWithCapture()
			handler := &HTTPHandler{MaxRequestBytes: limit, Audit: client}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/123/steps/step-1", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()

			env, ok := handler.decodeEnvelope(rec, req, "taskId", "123", "stepId", "step-1")

			if tt.wantStatus == 0 {
				require.True(t, ok, "body %s", rec.Body)
				assert.Equal(t, tt.wantCommand, env.Command)
				assert.Empty(t, capture.Records())
				if tt.wantDigest == "" {
					assert.Nil(t, env.digest)
					return
				}
				digest, err := json.Marshal(env.digest)
				require.NoError(t, err)
				assertAuditDigest(t, digest, tt.wantDigest)
				return
			}
			require.False(t, ok)
			assert.Equal(t, tt.wantStatus, rec.Code)
			want := httputil.MsgInvalidBody
			if tt.wantStatus == http.StatusRequestEntityTooLarge {
				want = httputil.MsgBodyTooLarge
			}
			assert.Contains(t, rec.Body.String(), want)
			recs := capture.Records()
			require.Len(t, recs, 1)
			assert.Equal(t, tt.wantStatus, recs[0].Metadata["status"])
			if tt.wantDigest == "" {
				assert.Empty(t, recs[0].Message)
				return
			}
			assertAuditDigest(t, recs[0].Message, tt.wantDigest)
		})
	}
}

// A submission must name the step it was made against; without one it is rejected before it
// reaches the task manager (nil here, so reaching it would panic).
func TestHandleCompleteTaskStep_RequiresStepID(t *testing.T) {
	handler := &HTTPHandler{MaxRequestBytes: 1024}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/123/steps/", strings.NewReader(`{"command":"approve","payload":{"key":"value"}}`))
	req.SetPathValue("id", "123")
	recorder := httptest.NewRecorder()

	handler.HandleCompleteTaskStep(recorder, req)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", recorder.Code)
	}
}

// A callback whose token is not one core produced is rejected before it reaches the task
// manager (nil here, so reaching it would panic).
func TestHandleCompleteTaskStepByToken_RejectsMalformedToken(t *testing.T) {
	client, capture := audit.NewWithCapture()
	handler := &HTTPHandler{MaxRequestBytes: 1024, Audit: client}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/callbacks/not-a-token", strings.NewReader(`{"command":"approve","payload":{}}`))
	req.SetPathValue("token", "not-a-token")
	recorder := httptest.NewRecorder()

	handler.HandleCompleteTaskStepByToken(recorder, req)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), errInvalidCallbackToken) {
		t.Fatalf("expected error body to mention %q, got %s", errInvalidCallbackToken, recorder.Body.String())
	}
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, "invalid_callback_token", recs[0].Metadata["error"])
}

// The token route takes the same envelope as the portal's, so a body without a command is
// rejected the same way.
func TestHandleCompleteTaskStepByToken_RequiresCommand(t *testing.T) {
	token, fetcher := callbackTask(t)
	handler := &HTTPHandler{MaxRequestBytes: 1024, Store: fetcher, CanAct: mayAct}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/callbacks/"+token, strings.NewReader(`{"payload":{}}`))
	req.SetPathValue("token", token)
	req = asCaller(req, userPrincipal("bob"))
	recorder := httptest.NewRecorder()

	handler.HandleCompleteTaskStepByToken(recorder, req)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", recorder.Code)
	}
}

func TestHandleCompleteTaskStep_AuditParseFailure(t *testing.T) {
	client, capture := audit.NewWithCapture()
	handler := NewHTTPHandler(nil, pendingFileTask(), nil, taskauthz.Catalog{}, nil, mayAct, nil, client, 1024)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1", strings.NewReader(`{invalid`))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-1")
	req = asCaller(req, userPrincipal("bob"))
	rec := httptest.NewRecorder()

	handler.HandleCompleteTaskStep(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.EventTask, recs[0].EventType)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, testTaskID, recs[0].TargetID)
	assert.Equal(t, http.StatusBadRequest, recs[0].Metadata["status"])
	assert.Equal(t, "step-1", recs[0].Metadata["stepId"])
	assert.Empty(t, recs[0].Message, "malformed JSON has no envelope to digest")
}

func TestWriteCompletion_DraftAndRejectedPayloadAreAudited(t *testing.T) {
	req := httptest.NewRequest(http.MethodPut, "/", nil)

	t.Run("draft", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{Audit: client}
		h.writeCompletion(httptest.NewRecorder(), req, nil, nil, FileDiff{}, "taskId", "t1", "stepId", "s1", "draft", true)
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, audit.StatusSuccess, recs[0].Status)
		assert.Equal(t, "t1", recs[0].TargetID)
		assert.Equal(t, "s1", recs[0].Metadata["stepId"])
		assert.Equal(t, true, recs[0].Metadata["draft"])
		_, hasCommand := recs[0].Metadata["command"]
		assert.False(t, hasCommand)
	})

	t.Run("invalid payload", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{Audit: client}
		h.writeCompletion(httptest.NewRecorder(), req, payloadschema.ErrInvalidPayload, nil, FileDiff{}, "taskId", "t1", "stepId", "s1", "command", "submit")
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, audit.StatusFailure, recs[0].Status)
		assert.Equal(t, "invalid_payload", recs[0].Metadata["error"])
		assert.Equal(t, "s1", recs[0].Metadata["stepId"])
		assert.Equal(t, "submit", recs[0].Metadata["command"])
	})

	t.Run("draft not enabled", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{Audit: client}
		h.writeCompletion(httptest.NewRecorder(), req, orchestrator.ErrDraftNotEnabled, nil, FileDiff{}, "taskId", "t1", "stepId", "s1", "draft", true)
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, "draft_not_enabled", recs[0].Metadata["error"])
		assert.Equal(t, true, recs[0].Metadata["draft"])
		assert.Equal(t, "s1", recs[0].Metadata["stepId"])
	})

	t.Run("success records added and removed files when present", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{Audit: client}
		h.writeCompletion(httptest.NewRecorder(), req, nil, nil, FileDiff{Added: []string{"k-new"}, Removed: []string{"k-old"}}, "taskId", "t1", "stepId", "s1", "command", "submit")
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, audit.StatusSuccess, recs[0].Status)
		assert.Equal(t, []string{"k-new"}, recs[0].Metadata["filesAdded"])
		assert.Equal(t, []string{"k-old"}, recs[0].Metadata["filesRemoved"])
	})

	t.Run("success omits the empty side of a file diff", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{Audit: client}
		h.writeCompletion(httptest.NewRecorder(), req, nil, nil, FileDiff{Removed: []string{"k-old"}}, "taskId", "t1", "stepId", "s1", "draft", true)
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, audit.StatusSuccess, recs[0].Status)
		assert.NotContains(t, recs[0].Metadata, "filesAdded")
		assert.Equal(t, []string{"k-old"}, recs[0].Metadata["filesRemoved"])
	})

	t.Run("failure omits file diff", func(t *testing.T) {
		var logBuf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{Audit: client}
		h.writeCompletion(httptest.NewRecorder(), req, payloadschema.ErrInvalidPayload, nil, FileDiff{Added: []string{"k-new"}, Removed: []string{"k-old"}}, "taskId", "t1", "stepId", "s1", "command", "submit")
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, "invalid_payload", recs[0].Metadata["error"])
		assert.NotContains(t, recs[0].Metadata, "filesAdded")
		assert.NotContains(t, recs[0].Metadata, "filesRemoved")
		assert.NotContains(t, logBuf.String(), "k-new")
		assert.NotContains(t, logBuf.String(), "k-old")
	})
}

// --- HandleGetTask ---------------------------------------------------------

const (
	testCaseID = "case-1"
	testTaskID = "task-1"
)

// agentTaskRenderConfig is a render config where an agent acts for the applicant:
// the same PENDING_USER state offers the agent an interactive workspace and the
// applicant a read-only notice, each gated on that role's ownership claim. Its task
// template reads agentTaskReadRoles.
const agentTaskRenderConfig = `{
  "id": "agent-task-flow:render",
  "sections": {
    "status_message": {
      "templateId": "waiting",
      "projector": "MARKDOWN",
      "visibleWhen": { "states": ["PENDING_USER"], "requireClaim": "role:applicant" }
    },
    "workspace": {
      "templateId": "form",
      "projector": "MARKDOWN",
      "visibleWhen": { "states": ["PENDING_USER"], "requireClaim": "role:agent" },
      "handles": [{ "command": "submit", "label": "Complete Selection", "element": "primary_action" }]
    }
  },
  "states": { "PENDING_USER": { "actions": [{ "command": "submit" }] } }
}`

// agentTaskReadRoles is the agent task template's read.roles: the agent first, as the
// one who acts.
const agentTaskReadRoles = `["agent", "applicant"]`

type fakeTaskFetcher struct {
	record store.TaskRecord
	found  bool
	// err, when set, is a failed read: GetTask returns it whatever found says.
	err   error
	calls int
	// renderConfig is the render config of record's task template, testTaskTemplateID.
	renderConfig string
	// readRoles is that task template's read.roles, as a JSON array, or "" for none.
	readRoles string
	// claimable is that task template's claimable.
	claimable bool
}

// testTaskTemplateID is the task template of the test tasks, in manifest version 1.
const testTaskTemplateID = "test-task"

// renderConfigOf resolves record's render config through manifest version 1 of an
// artifact set holding the task template testTaskTemplateID, which renders as
// f.renderConfig, is read by f.readRoles and is claimable when f.claimable. It also
// returns the set, for the zone view assembler and the task template resolver.
func (f *fakeTaskFetcher) renderConfigOf(t *testing.T) (RenderConfigOf, *artifact.Set) {
	t.Helper()
	read := ""
	if f.readRoles != "" {
		read = `,"read":{"roles":` + f.readRoles + `}`
	}
	if f.claimable {
		read += `,"claimable":true`
	}
	set, err := artifact.LoadSet(context.Background(), testutil.MemLoader{
		"manifest_v1.json": []byte(`{"artifacts":[
			{"id":"` + testTaskTemplateID + `","kind":"task_template","path":"task_template.json"},
			{"id":"` + testTaskTemplateID + `:render","kind":"generic_template","path":"render.json"}
		]}`),
		"task_template.json": []byte(`{"id":"` + testTaskTemplateID + `","type":"APPLICATION","workflow_id":"test-task-flow","render_config_id":"` + testTaskTemplateID + `:render"` + read + `}`),
		"render.json":        []byte(f.renderConfig),
	})
	require.NoError(t, err)
	return func(ctx context.Context, record store.TaskRecord) (json.RawMessage, error) {
		return renderconfig.Load(ctx, set, record)
	}, set
}

func (f *fakeTaskFetcher) GetTask(_ context.Context, taskID string) (store.TaskRecord, error) {
	f.calls++
	if f.err != nil {
		return store.TaskRecord{}, f.err
	}
	if !f.found {
		return store.TaskRecord{}, fmt.Errorf("%w: %s", store.ErrTaskNotFound, taskID)
	}
	return f.record, nil
}

type stubTemplates struct{ calls int }

func (s *stubTemplates) GetTemplate(context.Context, string) ([]byte, error) {
	s.calls++
	return []byte(`{"template":"body"}`), nil
}

// getTaskHandler builds a handler over a real uiprojector assembler, so the
// tests exercise the same claim-gated rendering production uses.
func getTaskHandler(t *testing.T, fetcher *fakeTaskFetcher, templates *stubTemplates) *HTTPHandler {
	t.Helper()
	asm, err := uiprojector.NewAssembler(templates, uiprojector.DefaultProjectors())
	if err != nil {
		t.Fatalf("build ui assembler: %v", err)
	}
	renderConfigOf, set := fetcher.renderConfigOf(t)
	return &HTTPHandler{
		Store:          fetcher,
		Assembler:      zoneview.NewZoneViewAssembler(zoneview.NewTaskRenderer(asm), set),
		AuthzCatalog:   taskauthz.Catalog{Roles: map[string]string{"applicant": "Applicant", "agent": "Agent"}},
		Files:          NewFileBinding(newFakeFileRefs(), nil, renderConfigOf),
		TaskTemplateOf: TaskTemplates(set),
		RenderConfigOf: renderConfigOf,
	}
}

func pendingAgentTask() *fakeTaskFetcher {
	return &fakeTaskFetcher{
		found: true,
		record: store.TaskRecord{
			TaskID:   testTaskID,
			TaskType: "APPLICATION",
			State:    "PENDING_USER",
			CaseID:   testCaseID,
			// The task template's render config is the fetcher's renderConfig.
			TaskTemplateID:  testTaskTemplateID,
			ManifestVersion: 1,
		},
		renderConfig: agentTaskRenderConfig,
		readRoles:    agentTaskReadRoles,
	}
}

// ownerInput builds the Input the authz gate attaches for a user holding
// tokenRole whose company owns the case in ownedRole.
func ownerInput(tokenRole, ownedRole string) taskauthz.Input {
	return taskauthz.Input{
		Kind:  taskauthz.KindUser,
		Roles: []string{tokenRole},
		OwnedRoles: func(context.Context, string) (map[string]bool, error) {
			return map[string]bool{ownedRole: true}, nil
		},
	}
}

func getTask(t *testing.T, h *HTTPHandler, in *taskauthz.Input) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+testTaskID, nil)
	req.SetPathValue("id", testTaskID)
	if in != nil {
		req = req.WithContext(taskauthz.WithInput(req.Context(), *in))
	}
	recorder := httptest.NewRecorder()
	h.HandleGetTask(recorder, req)
	return recorder
}

func decodeZoneView(t *testing.T, body string) zoneview.ZoneView {
	t.Helper()
	var zv zoneview.ZoneView
	if err := json.Unmarshal([]byte(body), &zv); err != nil {
		t.Fatalf("decode zone view: %v (body=%s)", err, body)
	}
	return zv
}

// decodeSlots indexes the rendered view by each entry's id (its section key),
// so assertions can ask which sections are present without depending on order.
func decodeSlots(t *testing.T, zv zoneview.ZoneView) map[string]zoneview.EnrichedComponent {
	t.Helper()
	var entries []zoneview.EnrichedComponent
	if err := json.Unmarshal(zv.View, &entries); err != nil {
		t.Fatalf("decode view: %v", err)
	}
	view := make(map[string]zoneview.EnrichedComponent, len(entries))
	for _, e := range entries {
		if _, dup := view[e.ID]; dup {
			t.Fatalf("duplicate view entry id %q", e.ID)
		}
		view[e.ID] = e
	}
	return view
}

// Without the gate's Input there is no principal to authorize, so nothing about
// the task may be revealed — not even whether it exists.
func TestHandleGetTask_UnauthenticatedBeforeAnyLookup(t *testing.T) {
	fetcher := pendingAgentTask()
	recorder := getTask(t, getTaskHandler(t, fetcher, &stubTemplates{}), nil)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", recorder.Code)
	}
	if fetcher.calls != 0 {
		t.Errorf("store was queried %d times, want 0", fetcher.calls)
	}
}

func TestHandleGetTask_MissingTask(t *testing.T) {
	in := ownerInput("Applicant", "applicant")
	recorder := getTask(t, getTaskHandler(t, &fakeTaskFetcher{}, &stubTemplates{}), &in)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", recorder.Code)
	}
}

// A task that could not be read is a server error, so the client retries, not a 404.
func TestHandleGetTask_FailedReadIsNotMissing(t *testing.T) {
	in := ownerInput("Applicant", "applicant")
	recorder := getTask(t, getTaskHandler(t, &fakeTaskFetcher{err: errors.New("db down")}, &stubTemplates{}), &in)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500", recorder.Code)
	}
}

// A caller who owns neither side gets exactly what a missing task returns, and
// the view is never assembled — no template fetch, no rendered payload.
func TestHandleGetTask_DeniedLooksIdenticalToMissing(t *testing.T) {
	templates := &stubTemplates{}
	handler := getTaskHandler(t, pendingAgentTask(), templates)

	in := taskauthz.Input{
		Kind:  taskauthz.KindUser,
		Roles: []string{"Applicant"},
		OwnedRoles: func(context.Context, string) (map[string]bool, error) {
			return map[string]bool{"applicant": false, "agent": false}, nil
		},
	}
	recorder := getTask(t, handler, &in)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), errTaskNotFound) {
		t.Errorf("body should be the not-found text, got %s", recorder.Body.String())
	}
	if templates.calls != 0 {
		t.Errorf("assembled %d templates on the denial path, want 0", templates.calls)
	}
}

// An M2M client owns no case, so it cannot read a task even holding the
// read scope.
func TestHandleGetTask_ClientPrincipalDenied(t *testing.T) {
	in := taskauthz.Input{Kind: taskauthz.KindClient, ClientID: "REVIEWER_CLIENT"}
	recorder := getTask(t, getTaskHandler(t, pendingAgentTask(), &stubTemplates{}), &in)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", recorder.Code)
	}
}

// A denied task read must emit a failure audit event.
func TestHandleGetTask_DeniedAudited(t *testing.T) {
	templates := &stubTemplates{}
	handler := getTaskHandler(t, pendingAgentTask(), templates)
	client, capture := audit.NewWithCapture()
	handler.Audit = client

	in := taskauthz.Input{
		Kind:  taskauthz.KindUser,
		Roles: []string{"Applicant"},
		OwnedRoles: func(context.Context, string) (map[string]bool, error) {
			return map[string]bool{"applicant": false, "agent": false}, nil
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+testTaskID, nil)
	req.SetPathValue("id", testTaskID)
	ctx := taskauthz.WithInput(req.Context(), in)
	ctx = authn.ContextWithPrincipal(ctx, &authn.Principal{
		Kind:   authn.KindUser,
		UserID: "user-applicant-1",
		Email:  "applicant@example.com",
	})
	req = req.WithContext(ctx)

	recorder := httptest.NewRecorder()
	handler.HandleGetTask(recorder, req)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", recorder.Code)
	}

	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.ActionRead, recs[0].Action)
	assert.Equal(t, audit.TargetTask, recs[0].TargetType)
	assert.Equal(t, audit.EventTask, recs[0].EventType)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, audit.ActorMember, recs[0].ActorType)
	assert.Equal(t, "user-applicant-1", recs[0].ActorID)
	assert.NotEmpty(t, recs[0].Timestamp)
	assert.Equal(t, testTaskID, recs[0].TargetID)
	assert.Equal(t, "task read access denied", recs[0].Metadata["error"])
}

// A successful task read must emit a success audit event (counterpart to DeniedAudited).
func TestHandleGetTask_SuccessAudited(t *testing.T) {
	handler := getTaskHandler(t, pendingAgentTask(), &stubTemplates{})
	client, capture := audit.NewWithCapture()
	handler.Audit = client

	in := ownerInput("Applicant", "applicant")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+testTaskID, nil)
	req.SetPathValue("id", testTaskID)
	ctx := taskauthz.WithInput(req.Context(), in)
	ctx = authn.ContextWithPrincipal(ctx, &authn.Principal{
		Kind:   authn.KindUser,
		UserID: "user-applicant-1",
	})
	req = req.WithContext(ctx)

	recorder := httptest.NewRecorder()
	handler.HandleGetTask(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.EventTask, recs[0].EventType)
	assert.Equal(t, audit.ActionRead, recs[0].Action)
	assert.Equal(t, audit.TargetTask, recs[0].TargetType)
	assert.Equal(t, audit.StatusSuccess, recs[0].Status)
	assert.Equal(t, testTaskID, recs[0].TargetID)
	assert.Equal(t, "user-applicant-1", recs[0].ActorID)
}

// The view reports the manifest version the task resolves its templates through, which
// its forms load their static data at.
func TestHandleGetTask_ReportsManifestVersion(t *testing.T) {
	handler := getTaskHandler(t, pendingAgentTask(), &stubTemplates{})
	in := ownerInput("Applicant", "applicant")

	recorder := getTask(t, handler, &in)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var body struct {
		ManifestVersion *int `json:"manifest_version"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.NotNil(t, body.ManifestVersion, "manifest_version is missing from the view")
	assert.Equal(t, 1, *body.ManifestVersion)
}

// When handler.Audit is nil, a denied task read must not panic and still return 404.
func TestHandleGetTask_DeniedNilAuditDoesNotPanic(t *testing.T) {
	templates := &stubTemplates{}
	handler := getTaskHandler(t, pendingAgentTask(), templates)
	handler.Audit = nil

	in := taskauthz.Input{
		Kind:  taskauthz.KindUser,
		Roles: []string{"Applicant"},
		OwnedRoles: func(context.Context, string) (map[string]bool, error) {
			return map[string]bool{"applicant": false, "agent": false}, nil
		},
	}
	recorder := getTask(t, handler, &in)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), errTaskNotFound) {
		t.Errorf("body should be the not-found text, got %s", recorder.Body.String())
	}
}

// The read.roles allowlist narrows access even for a genuine owner.
func TestHandleGetTask_OwnedRoleNotAdmittedByReadPolicy(t *testing.T) {
	fetcher := pendingAgentTask()
	fetcher.readRoles = `["agent"]`
	in := ownerInput("Applicant", "applicant")

	recorder := getTask(t, getTaskHandler(t, fetcher, &stubTemplates{}), &in)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", recorder.Code)
	}
}

// A task template that does not load is a real failure, not a denial: a 500 says
// "fix the template", a 404 would quietly hide the task instead.
func TestHandleGetTask_MalformedTaskTemplateIsNotADenial(t *testing.T) {
	fetcher := pendingAgentTask()
	fetcher.readRoles = `"applicant"` // a string, where read.roles is a list
	in := ownerInput("Applicant", "applicant")

	recorder := getTask(t, getTaskHandler(t, fetcher, &stubTemplates{}), &in)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500: %s", recorder.Code, recorder.Body.String())
	}
}

// The task view names the task by its render config's title, else by its task template.
func TestHandleGetTask_Title(t *testing.T) {
	for name, tc := range map[string]struct {
		renderConfig string
		want         string
	}{
		"render config title":         {`{"id":"x:render","title":"Select the goods","sections":{}}`, "Select the goods"},
		"no title, the task template": {`{"id":"x:render","sections":{}}`, testTaskTemplateID},
	} {
		t.Run(name, func(t *testing.T) {
			fetcher := pendingAgentTask()
			fetcher.renderConfig = tc.renderConfig
			in := ownerInput("Applicant", "applicant")

			recorder := getTask(t, getTaskHandler(t, fetcher, &stubTemplates{}), &in)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var body struct {
				Title string `json:"title"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			assert.Equal(t, tc.want, body.Title)
		})
	}
}

// The headline behavior: one task, one state, two roles, two different views —
// and the submit affordance travels only with the section that owns it.
func TestHandleGetTask_ClaimsShapeTheViewPerRole(t *testing.T) {
	tests := []struct {
		name        string
		tokenRole   string
		ownedRole   string
		wantSlot    string
		wantAbsent  string
		wantHandles int
	}{
		{
			name:        "agent gets the interactive workspace",
			tokenRole:   "Agent",
			ownedRole:   "agent",
			wantSlot:    "workspace",
			wantAbsent:  "status_message",
			wantHandles: 1,
		},
		{
			name:        "applicant gets the waiting notice and no affordance",
			tokenRole:   "Applicant",
			ownedRole:   "applicant",
			wantSlot:    "status_message",
			wantAbsent:  "workspace",
			wantHandles: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := ownerInput(tt.tokenRole, tt.ownedRole)
			recorder := getTask(t, getTaskHandler(t, pendingAgentTask(), &stubTemplates{}), &in)

			if recorder.Code != http.StatusOK {
				t.Fatalf("got %d, want 200: %s", recorder.Code, recorder.Body.String())
			}
			zv := decodeZoneView(t, recorder.Body.String())
			if zv.TaskID != testTaskID || zv.State != "PENDING_USER" {
				t.Errorf("got task %q state %q, want %q PENDING_USER", zv.TaskID, zv.State, testTaskID)
			}
			view := decodeSlots(t, zv)
			if len(view) != 1 {
				t.Fatalf("got %d slots %v, want exactly 1", len(view), view)
			}
			got, ok := view[tt.wantSlot]
			if !ok {
				t.Fatalf("slot %q missing from view %v", tt.wantSlot, view)
			}
			if _, ok := view[tt.wantAbsent]; ok {
				t.Errorf("slot %q must not be visible to this role", tt.wantAbsent)
			}
			if len(got.Handles) != tt.wantHandles {
				t.Errorf("got %d handles, want %d", len(got.Handles), tt.wantHandles)
			}
		})
	}
}

// A company that is both applicant and agent on one case still sees only the
// view for the role its token carries.
func TestHandleGetTask_SameCompanyBothSlotsFollowsTheTokenRole(t *testing.T) {
	in := taskauthz.Input{
		Kind:  taskauthz.KindUser,
		Roles: []string{"Agent"},
		OwnedRoles: func(context.Context, string) (map[string]bool, error) {
			return map[string]bool{"applicant": true, "agent": true}, nil
		},
	}
	recorder := getTask(t, getTaskHandler(t, pendingAgentTask(), &stubTemplates{}), &in)

	if recorder.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	view := decodeSlots(t, decodeZoneView(t, recorder.Body.String()))
	if _, ok := view["workspace"]; !ok {
		t.Errorf("want the workspace for an Agent token, got %v", view)
	}
	if _, ok := view["status_message"]; ok {
		t.Error("the applicant notice must not be visible to an Agent token")
	}
}

// An applicant acting as its own agent — one user holding both roles at a company
// filling both slots — is genuinely eligible for both. Without precedence they would
// be served the agent form and the "waiting for your agent" notice on the same screen.
// read.roles order must resolve that to exactly one section.
func TestHandleGetTask_DualRoleUserGetsOneViewNotBoth(t *testing.T) {
	bothRoles := func() taskauthz.Input {
		return taskauthz.Input{
			Kind:  taskauthz.KindUser,
			Roles: []string{"Applicant", "Agent"},
			OwnedRoles: func(context.Context, string) (map[string]bool, error) {
				return map[string]bool{"applicant": true, "agent": true}, nil
			},
		}
	}

	tests := []struct {
		name       string
		readRoles  string
		wantSlot   string
		wantAbsent string
	}{
		{
			// agentTaskReadRoles: the agent is the actor, so they get the form.
			name:       "agent first yields the workspace",
			readRoles:  `["agent", "applicant"]`,
			wantSlot:   "workspace",
			wantAbsent: "status_message",
		},
		{
			name:       "applicant first yields the notice",
			readRoles:  `["applicant", "agent"]`,
			wantSlot:   "status_message",
			wantAbsent: "workspace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := pendingAgentTask()
			fetcher.readRoles = tt.readRoles
			in := bothRoles()

			recorder := getTask(t, getTaskHandler(t, fetcher, &stubTemplates{}), &in)
			if recorder.Code != http.StatusOK {
				t.Fatalf("got %d, want 200: %s", recorder.Code, recorder.Body.String())
			}
			view := decodeSlots(t, decodeZoneView(t, recorder.Body.String()))
			if len(view) != 1 {
				t.Fatalf("got %d slots %v, want exactly 1 — a dual-role user must not see both views", len(view), view)
			}
			if _, ok := view[tt.wantSlot]; !ok {
				t.Errorf("slot %q missing from view %v", tt.wantSlot, view)
			}
			if _, ok := view[tt.wantAbsent]; ok {
				t.Errorf("slot %q must not be rendered alongside %q", tt.wantAbsent, tt.wantSlot)
			}
		})
	}
}

// A render config naming a claim the app cannot produce is a configuration bug.
// It must surface as a 500, not quietly hide the section.
func TestHandleGetTask_UnknownClaimInConfigIsAnError(t *testing.T) {
	fetcher := pendingAgentTask()
	fetcher.readRoles = `["applicant"]`
	fetcher.renderConfig = `{
	  "sections": {
	    "workspace": {
	      "templateId": "form",
	      "projector": "MARKDOWN",
	      "visibleWhen": { "requireClaim": "role:unknown" }
	    }
	  }
	}`
	in := ownerInput("Applicant", "applicant")

	recorder := getTask(t, getTaskHandler(t, fetcher, &stubTemplates{}), &in)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500: %s", recorder.Code, recorder.Body.String())
	}
}

// --- File fields -----------------------------------------------------------

const fileTaskRenderConfig = `{
  "id": "x:render",
  "files": ["form.invoice"],
  "sections": {
    "workspace": { "templateId": "form", "projector": "FORM", "dataKey": "form" }
  },
  "states": { "PENDING_USER": { "actions": [{ "command": "submit" }] } }
}`

func pendingFileTask() *fakeTaskFetcher {
	return &fakeTaskFetcher{
		found: true,
		record: store.TaskRecord{
			TaskID:               testTaskID,
			TaskType:             "APPLICATION",
			State:                "PENDING_USER",
			CaseID:               testCaseID,
			TaskTemplateID:       testTaskTemplateID,
			ManifestVersion:      1,
			ActiveTaskTemplateID: "form-step",
			ActiveStepID:         "step-1",
			Data:                 map[string]any{"form": map[string]any{"invoice": "stored-invoice-key"}},
		},
		renderConfig: fileTaskRenderConfig,
	}
}

// A reader gets a reference to each declared file, never its stored value.
// It can be submitted back only when the reader can act on the step.
func TestHandleGetTask_GivesFileReferences(t *testing.T) {
	readOnly := []fileaccess.Scope{fileaccess.ScopeRead}
	tests := []struct {
		name       string
		canAct     CanAct
		wantScopes []fileaccess.Scope
	}{
		{"reader who can act", func(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) { return true, nil }, readSubmit},
		{"reader who can't act", func(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) { return false, nil }, readOnly},
		{"failure to decide", func(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) {
			return true, errors.New("registry down")
		}, readOnly},
		{"no CanAct", nil, readOnly},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs := newFakeFileRefs()
			fetcher := pendingFileTask()
			h := getTaskHandler(t, fetcher, &stubTemplates{})
			renderConfigOf, _ := fetcher.renderConfigOf(t)
			h.Files = NewFileBinding(refs, nil, renderConfigOf)
			var asked taskauthz.Input
			if tt.canAct != nil {
				h.CanAct = func(ctx context.Context, record store.TaskRecord, in taskauthz.Input) (bool, error) {
					assert.Equal(t, testTaskID, record.TaskID)
					asked = in
					return tt.canAct(ctx, record, in)
				}
			}

			req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+testTaskID, nil)
			req.SetPathValue("id", testTaskID)
			in := ownerInput("Applicant", "applicant")
			ctx := taskauthz.WithInput(req.Context(), in)
			req = req.WithContext(authn.ContextWithPrincipal(ctx, userPrincipal("alice")))
			recorder := httptest.NewRecorder()
			h.HandleGetTask(recorder, req)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			assert.Contains(t, recorder.Body.String(), `"invoice":"ref1"`)
			assert.NotContains(t, recorder.Body.String(), "stored-invoice-key")
			value, err := refs.Resolve(userPrincipal("alice"), "ref1", fileaccess.ScopeRead)
			require.NoError(t, err)
			assert.Equal(t, "stored-invoice-key", value)
			assert.Equal(t, tt.wantScopes, refs.issued["ref1"].scopes)
			if tt.canAct != nil {
				assert.Equal(t, in.Roles, asked.Roles, "CanAct must be asked about the reader")
			}
			assert.Equal(t, "stored-invoice-key", fetcher.record.Data["form"].(map[string]any)["invoice"], "the stored record must not change")
		})
	}
}

func TestHandleGetTask_BadFileDeclarationIsAnError(t *testing.T) {
	fetcher := pendingFileTask()
	fetcher.renderConfig = `{"id":"x:render","files":["form.invoice[0]"],"sections":{}}`
	in := ownerInput("Applicant", "applicant")
	recorder := getTask(t, getTaskHandler(t, fetcher, &stubTemplates{}), &in)

	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
}

// submitStep posts payload to the portal route as p. The handler has no task
// manager, so a request that got past the file references would panic.
func submitStep(t *testing.T, fetcher *fakeTaskFetcher, refs *fakeFileRefs, stepID string, p *authn.Principal, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	var calls int
	h := &HTTPHandler{
		Store:           fetcher,
		Files:           NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fetcher.renderConfig)),
		CanAct:          mayAct,
		MaxRequestBytes: 1024,
	}
	body, err := json.Marshal(map[string]any{"command": "submit", "payload": payload})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/"+stepID, strings.NewReader(string(body)))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", stepID)
	req = asCaller(req, p)
	recorder := httptest.NewRecorder()
	h.HandleCompleteTaskStep(recorder, req)
	return recorder
}

func TestHandleCompleteTaskStep_RefusesFileReferences(t *testing.T) {
	refs := newFakeFileRefs()
	alicesRef, _ := refs.Issue(userPrincipal("alice"), "k", readSubmit...)
	expiredRef, _ := refs.Issue(userPrincipal("bob"), "k", readSubmit...)
	refs.expired[expiredRef] = true
	readOnlyRef, _ := refs.Issue(userPrincipal("bob"), "k", fileaccess.ScopeRead)

	tests := []struct {
		name       string
		fetcher    *fakeTaskFetcher
		stepID     string
		payload    map[string]any
		wantStatus int
	}{
		{"missing task", &fakeTaskFetcher{}, "step-1", map[string]any{}, http.StatusNotFound},
		{"task could not be read", &fakeTaskFetcher{err: errors.New("db down")}, "step-1", map[string]any{}, http.StatusInternalServerError},
		{"step no longer active", pendingFileTask(), "step-0", map[string]any{"invoice": alicesRef}, http.StatusConflict},
		{"someone else's file", pendingFileTask(), "step-1", map[string]any{"invoice": alicesRef}, http.StatusForbidden},
		{"a raw storage key", pendingFileTask(), "step-1", map[string]any{"invoice": "stored-invoice-key"}, http.StatusBadRequest},
		{"expired file", pendingFileTask(), "step-1", map[string]any{"invoice": expiredRef}, http.StatusGone},
		{"a file that can't be submitted", pendingFileTask(), "step-1", map[string]any{"invoice": readOnlyRef}, http.StatusForbidden},
		{"a list where one file is declared", pendingFileTask(), "step-1", map[string]any{"invoice": []any{alicesRef, expiredRef}}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := submitStep(t, tt.fetcher, refs, tt.stepID, userPrincipal("bob"), tt.payload)
			assert.Equal(t, tt.wantStatus, recorder.Code, recorder.Body.String())
		})
	}
}

func TestHandleCompleteTaskStep_AuditsFileDenial(t *testing.T) {
	refs := newFakeFileRefs()
	alicesRef, err := refs.Issue(userPrincipal("alice"), "k", readSubmit...)
	require.NoError(t, err)
	client, capture := audit.NewWithCapture()
	var calls int
	h := &HTTPHandler{
		Store:           pendingFileTask(),
		Files:           NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig)),
		CanAct:          mayAct,
		MaxRequestBytes: 1024,
		Audit:           client,
	}
	body, err := json.Marshal(map[string]any{"command": "submit", "payload": map[string]any{"invoice": alicesRef}})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1", strings.NewReader(string(body)))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-1")
	req = asCaller(req, userPrincipal("bob"))

	h.HandleCompleteTaskStep(httptest.NewRecorder(), req)

	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, testTaskID, recs[0].TargetID)
	assert.Equal(t, "step-1", recs[0].Metadata["stepId"])
	assert.Equal(t, "file_not_yours", recs[0].Metadata["error"])
	assert.Equal(t, http.StatusForbidden, recs[0].Metadata["status"])
	assert.Equal(t, "submit", recs[0].Metadata["command"])
	assertAuditDigest(t, recs[0].Message, encodedEnvelope("submit", map[string]any{"invoice": alicesRef}))
}

func TestHandleCompleteTaskStep_AuditsFileResolveFailure(t *testing.T) {
	client, capture := audit.NewWithCapture()
	var calls int
	h := &HTTPHandler{
		Store:           pendingFileTask(),
		Files:           NewFileBinding(newFakeFileRefs(), namespaces(map[string]string{}, &calls), fixedRenderConfig(fileTaskRenderConfig)),
		CanAct:          mayAct,
		MaxRequestBytes: 1024,
		Audit:           client,
	}
	body, err := json.Marshal(map[string]any{"command": "submit", "payload": map[string]any{"invoice": "ref1"}})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1", strings.NewReader(string(body)))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-1")
	req = asCaller(req, userPrincipal("bob"))
	rec := httptest.NewRecorder()

	h.HandleCompleteTaskStep(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, "file_resolve_failed", recs[0].Metadata["error"])
	assert.Equal(t, http.StatusInternalServerError, recs[0].Metadata["status"])
}

// A submission for a step the task has left is refused before its body is read, so its
// audit record names the step but neither the command nor the body's size and hash.
func TestHandleCompleteTaskStep_AuditsStaleStepBeforeReadingTheBody(t *testing.T) {
	client, capture := audit.NewWithCapture()
	var calls int
	h := &HTTPHandler{
		Store:           pendingFileTask(),
		Files:           NewFileBinding(newFakeFileRefs(), namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig)),
		CanAct:          mayAct,
		MaxRequestBytes: 1024,
		Audit:           client,
	}
	body := &countingReader{r: strings.NewReader(`{"command":"submit","payload":{}}`)}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-0", body)
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-0")
	req = asCaller(req, userPrincipal("bob"))
	rec := httptest.NewRecorder()

	h.HandleCompleteTaskStep(rec, req)

	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Zero(t, body.n, "body bytes read")
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, "stale_step", recs[0].Metadata["error"])
	assert.Equal(t, "step-0", recs[0].Metadata["stepId"])
	_, hasCommand := recs[0].Metadata["command"]
	assert.False(t, hasCommand)
	assert.Empty(t, recs[0].Message)
}

// A draft for a step the task has left is refused before its body is read, so its audit
// record has no size and hash.
func TestHandleSaveDraft_AuditsStaleStepAsDraft(t *testing.T) {
	client, capture := audit.NewWithCapture()
	var calls int
	h := &HTTPHandler{
		Store:           pendingFileTask(),
		Files:           NewFileBinding(newFakeFileRefs(), namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig)),
		CanAct:          mayAct,
		MaxRequestBytes: 1024,
		Audit:           client,
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+testTaskID+"/steps/step-0/draft", strings.NewReader(`{"payload":{}}`))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-0")
	req = asCaller(req, userPrincipal("bob"))
	rec := httptest.NewRecorder()

	h.HandleSaveDraft(rec, req)

	require.Equal(t, http.StatusConflict, rec.Code)
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, "stale_step", recs[0].Metadata["error"])
	assert.Equal(t, "step-0", recs[0].Metadata["stepId"])
	assert.Equal(t, true, recs[0].Metadata["draft"])
	_, hasCommand := recs[0].Metadata["command"]
	assert.False(t, hasCommand)
	assert.Empty(t, recs[0].Message)
}

func TestEnvelopeDigest_HashesLiteralEncoding(t *testing.T) {
	const raw = `{"command":"submit","payload":{"note":"hi"}}`
	client, _ := audit.NewWithCapture()
	h := &HTTPHandler{Audit: client}
	var req completeTaskStepRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))

	got, ok := h.envelopeDigest(req).(map[string]any)
	require.True(t, ok)
	sum := sha256.Sum256([]byte(raw))
	assert.Equal(t, len(raw), got["bytes"])
	assert.Equal(t, hex.EncodeToString(sum[:]), got["sha256"])
}

func TestEnvelopeDigest_SkippedWhenAuditNil(t *testing.T) {
	h := &HTTPHandler{}
	assert.Nil(t, h.envelopeDigest(completeTaskStepRequest{Command: "submit", Payload: map[string]any{"n": 1}}))
}

func TestEnvelopeDigest_MarshalFailure(t *testing.T) {
	client, _ := audit.NewWithCapture()
	h := &HTTPHandler{Audit: client}
	got := h.envelopeDigest(map[string]any{"bad": make(chan int)})
	assert.Equal(t, map[string]any{"error": "payload not recorded"}, got)
}

func TestHandleSaveDraft_AuditsWhenCommandPresent(t *testing.T) {
	client, capture := audit.NewWithCapture()
	h := &HTTPHandler{MaxRequestBytes: 1024, Audit: client, Store: pendingFileTask(), CanAct: mayAct}
	const body = `{"command":"submit","payload":{"note":"x"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+testTaskID+"/steps/step-1/draft", strings.NewReader(body))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", "step-1")
	req = asCaller(req, userPrincipal("bob"))
	rec := httptest.NewRecorder()
	h.HandleSaveDraft(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, true, recs[0].Metadata["draft"])
	assert.Equal(t, "submit", recs[0].Metadata["command"])
	assertAuditDigest(t, recs[0].Message, body)
	saved := encodedEnvelope("", map[string]any{"note": "x"})
	assert.NotEqual(t, body, saved)
	sum := sha256.Sum256([]byte(saved))
	assert.NotContains(t, string(recs[0].Message), hex.EncodeToString(sum[:]))
}

func TestHandleCompleteTaskStep_AuditsSuccessDigest(t *testing.T) {
	client, capture := audit.NewWithCapture()
	h, _, _ := draftValidationFixture(t)
	h.Audit = client
	const secret = "pii-should-not-reach-system-logs"
	body := `{"command":"submit","payload":{"reference":"R-1","name":"Alice","note":"` + secret + `"}}`

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	rec := callStep(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1", body, h.HandleCompleteTaskStep)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusSuccess, recs[0].Status)
	assert.Equal(t, "submit", recs[0].Metadata["command"])
	assertAuditDigest(t, recs[0].Message, encodedEnvelope("submit", map[string]any{
		"reference": "R-1", "name": "Alice", "note": secret,
	}))
	assert.NotContains(t, logBuf.String(), secret)
	assert.NotContains(t, string(recs[0].Message), secret)
}

func TestHandleSaveDraft_AuditsSuccessDigest(t *testing.T) {
	client, capture := audit.NewWithCapture()
	h, _, _ := draftValidationFixture(t)
	h.Audit = client
	body := `{"payload":{"reference":"R-1","note":"half done"}}`

	rec := callStep(http.MethodPut, "/api/v1/tasks/"+testTaskID+"/steps/step-1/draft", body, h.HandleSaveDraft)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusSuccess, recs[0].Status)
	assert.Equal(t, true, recs[0].Metadata["draft"])
	assertAuditDigest(t, recs[0].Message, encodedEnvelope("", map[string]any{
		"reference": "R-1", "note": "half done",
	}))
}

func TestHandleCompleteTaskStepByToken_AuditsSuccessDigest(t *testing.T) {
	client, capture := audit.NewWithCapture()
	h, db, _ := draftValidationFixture(t)
	h.Audit = client
	const taskID = "6aad0417-9a6d-4407-9509-2e51d8fcae99"
	const stepID = "ca7ed707-1dba-43ca-94bf-10eddf00df3c"
	db.record.TaskID = taskID
	db.record.ActiveStepID = stepID
	token, err := callbacktoken.Encode(taskID, stepID)
	require.NoError(t, err)
	body := `{"command":"submit","payload":{"reference":"R-1","name":"Alice"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/callbacks/"+token, strings.NewReader(body))
	req.SetPathValue("token", token)
	req = asCaller(req, userPrincipal("bob"))
	rec := httptest.NewRecorder()

	h.HandleCompleteTaskStepByToken(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusSuccess, recs[0].Status)
	assert.Equal(t, taskID, recs[0].TargetID)
	assertAuditDigest(t, recs[0].Message, encodedEnvelope("submit", map[string]any{
		"reference": "R-1", "name": "Alice",
	}))
}

func TestHandleCompleteTaskStep_AuditsParseFailures(t *testing.T) {
	t.Run("trailing data digests the first value", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{MaxRequestBytes: 1024, Audit: client, Store: pendingFileTask(), CanAct: mayAct}
		const first = `{"command":"submit","payload":{"note":"x"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1",
			strings.NewReader(first+`{"extra":true}`))
		req.SetPathValue("id", testTaskID)
		req.SetPathValue("stepId", "step-1")
		req = asCaller(req, userPrincipal("bob"))
		rec := httptest.NewRecorder()
		h.HandleCompleteTaskStep(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := capture.Records()
		require.Len(t, recs, 1)
		assertAuditDigest(t, recs[0].Message, first)
	})

	t.Run("a draft parse failure is marked as a draft", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{MaxRequestBytes: 1024, Audit: client, Store: pendingFileTask(), CanAct: mayAct}
		req := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+testTaskID+"/steps/step-1/draft",
			strings.NewReader(`{"payload":{}}{"extra":true}`))
		req.SetPathValue("id", testTaskID)
		req.SetPathValue("stepId", "step-1")
		req = asCaller(req, userPrincipal("bob"))
		rec := httptest.NewRecorder()
		h.HandleSaveDraft(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, true, recs[0].Metadata["draft"])
	})

	t.Run("reserved command key stays in the digest", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{MaxRequestBytes: 1024, Audit: client, Store: pendingFileTask(), CanAct: mayAct}
		const body = `{"command":"submit","payload":{"__command":"x","note":"y"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1",
			strings.NewReader(body))
		req.SetPathValue("id", testTaskID)
		req.SetPathValue("stepId", "step-1")
		req = asCaller(req, userPrincipal("bob"))
		rec := httptest.NewRecorder()
		h.HandleCompleteTaskStep(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := capture.Records()
		require.Len(t, recs, 1)
		assertAuditDigest(t, recs[0].Message, body)
		without := encodedEnvelope("submit", map[string]any{"note": "y"})
		sum := sha256.Sum256([]byte(without))
		assert.NotContains(t, string(recs[0].Message), hex.EncodeToString(sum[:]))
	})

	t.Run("a payload that is not an object has no digest", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h := &HTTPHandler{MaxRequestBytes: 1024, Audit: client, Store: pendingFileTask(), CanAct: mayAct}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1",
			strings.NewReader(`{"command":"submit","payload":"x"}`))
		req.SetPathValue("id", testTaskID)
		req.SetPathValue("stepId", "step-1")
		req = asCaller(req, userPrincipal("bob"))
		rec := httptest.NewRecorder()
		h.HandleCompleteTaskStep(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Empty(t, recs[0].Message)
	})
}

func TestResolveFiles_StoresTheValues(t *testing.T) {
	refs := newFakeFileRefs()
	ref, _ := refs.Issue(userPrincipal("alice"), "stored-invoice-key", readSubmit...)
	newRef, _ := refs.Issue(userPrincipal("alice"), "new-invoice-key", readSubmit...)
	var calls int
	h := &HTTPHandler{Store: pendingFileTask(), Files: NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig))}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req = req.WithContext(authn.ContextWithPrincipal(req.Context(), userPrincipal("alice")))
	payload := map[string]any{"invoice": ref, "__command": "submit"}

	record := pendingFileTask().record
	diff, err := h.resolveFiles(req.Context(), record, payload)

	require.NoError(t, err)
	assert.Equal(t, map[string]any{"invoice": "stored-invoice-key", "__command": "submit"}, payload)
	assert.Empty(t, diff.Added)
	assert.Empty(t, diff.Removed)

	replaced := map[string]any{"invoice": newRef, "__command": "submit"}
	diff, err = h.resolveFiles(req.Context(), record, replaced)
	require.NoError(t, err)
	assert.Equal(t, []string{"new-invoice-key"}, diff.Added)
	assert.Equal(t, []string{"stored-invoice-key"}, diff.Removed)
}

// A successful draft that replaces a stored file records the keys on the UPDATE audit.
func TestHandleSaveDraft_AuditsFileChanges(t *testing.T) {
	client, capture := audit.NewWithCapture()
	h, db, _ := draftValidationFixture(t)
	h.Audit = client
	refs := newFakeFileRefs()
	var calls int
	h.Files = NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig))
	db.record.Data = map[string]any{"form": map[string]any{"reference": "R-1", "invoice": "stored-invoice-key"}}
	newRef, err := refs.Issue(userPrincipal("bob"), "new-invoice-key", readSubmit...)
	require.NoError(t, err)

	rec := callStep(http.MethodPut, "/api/v1/tasks/"+testTaskID+"/steps/step-1/draft",
		`{"payload":{"reference":"R-1","invoice":"`+newRef+`"}}`, h.HandleSaveDraft)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusSuccess, recs[0].Status)
	assert.Equal(t, true, recs[0].Metadata["draft"])
	assert.Equal(t, []string{"new-invoice-key"}, recs[0].Metadata["filesAdded"])
	assert.Equal(t, []string{"stored-invoice-key"}, recs[0].Metadata["filesRemoved"])
	assert.Equal(t, "new-invoice-key", db.record.Data["form"].(map[string]any)["invoice"])
}

// A successful submission records file changes on the UPDATE audit; a rejected
// submission omits them even when file references resolved cleanly.
func TestHandleCompleteTaskStep_AuditsFileChanges(t *testing.T) {
	t.Run("success records added and removed files", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h, db, _ := draftValidationFixture(t)
		h.Audit = client
		refs := newFakeFileRefs()
		var calls int
		h.Files = NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig))
		db.record.Data = map[string]any{"form": map[string]any{"reference": "R-1", "invoice": "stored-invoice-key"}}
		newRef, err := refs.Issue(userPrincipal("bob"), "new-invoice-key", readSubmit...)
		require.NoError(t, err)

		rec := callStep(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1",
			`{"command":"submit","payload":{"reference":"R-1","name":"Alice","invoice":"`+newRef+`"}}`, h.HandleCompleteTaskStep)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, audit.StatusSuccess, recs[0].Status)
		assert.Equal(t, "submit", recs[0].Metadata["command"])
		assert.NotContains(t, recs[0].Metadata, "draft")
		assert.Equal(t, []string{"new-invoice-key"}, recs[0].Metadata["filesAdded"])
		assert.Equal(t, []string{"stored-invoice-key"}, recs[0].Metadata["filesRemoved"])
		assert.Equal(t, "new-invoice-key", db.record.Data["form"].(map[string]any)["invoice"])
	})

	t.Run("validation failure omits file changes", func(t *testing.T) {
		client, capture := audit.NewWithCapture()
		h, db, _ := draftValidationFixture(t)
		h.Audit = client
		refs := newFakeFileRefs()
		var calls int
		h.Files = NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig))
		db.record.Data = map[string]any{"form": map[string]any{"reference": "R-1", "invoice": "stored-invoice-key"}}
		newRef, err := refs.Issue(userPrincipal("bob"), "new-invoice-key", readSubmit...)
		require.NoError(t, err)

		// Missing required "name" fails payload validation after resolveFiles computes the diff.
		rec := callStep(http.MethodPost, "/api/v1/tasks/"+testTaskID+"/steps/step-1",
			`{"command":"submit","payload":{"reference":"R-1","invoice":"`+newRef+`"}}`, h.HandleCompleteTaskStep)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		recs := capture.Records()
		require.Len(t, recs, 1)
		assert.Equal(t, audit.StatusFailure, recs[0].Status)
		assert.Equal(t, "invalid_payload", recs[0].Metadata["error"])
		assert.NotContains(t, recs[0].Metadata, "filesAdded")
		assert.NotContains(t, recs[0].Metadata, "filesRemoved")
	})
}

func TestHandleCompleteTaskStepByToken_AuditsFileChanges(t *testing.T) {
	client, capture := audit.NewWithCapture()
	h, db, _ := draftValidationFixture(t)
	h.Audit = client
	const taskID = "6aad0417-9a6d-4407-9509-2e51d8fcae99"
	const stepID = "ca7ed707-1dba-43ca-94bf-10eddf00df3c"
	db.record.TaskID = taskID
	db.record.ActiveStepID = stepID
	db.record.Data = map[string]any{"form": map[string]any{"reference": "R-1", "invoice": "stored-invoice-key"}}
	refs := newFakeFileRefs()
	var calls int
	h.Files = NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fileTaskRenderConfig))
	newRef, err := refs.Issue(userPrincipal("bob"), "new-invoice-key", readSubmit...)
	require.NoError(t, err)

	token, err := callbacktoken.Encode(taskID, stepID)
	require.NoError(t, err)
	body := `{"command":"submit","payload":{"reference":"R-1","name":"Alice","invoice":"` + newRef + `"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/callbacks/"+token, strings.NewReader(body))
	req.SetPathValue("token", token)
	req = asCaller(req, userPrincipal("bob"))
	rec := httptest.NewRecorder()

	h.HandleCompleteTaskStepByToken(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusSuccess, recs[0].Status)
	assert.Equal(t, taskID, recs[0].TargetID)
	assert.Equal(t, "submit", recs[0].Metadata["command"])
	assert.Equal(t, []string{"new-invoice-key"}, recs[0].Metadata["filesAdded"])
	assert.Equal(t, []string{"stored-invoice-key"}, recs[0].Metadata["filesRemoved"])
	assert.Equal(t, "new-invoice-key", db.record.Data["form"].(map[string]any)["invoice"])
}

// --- HandleSaveDraft -------------------------------------------------------

// saveDraft puts body to the draft route as p. The handler has no task manager,
// so a request that got past the checks before it would panic.
func saveDraft(t *testing.T, fetcher *fakeTaskFetcher, refs *fakeFileRefs, stepID string, p *authn.Principal, body string) *httptest.ResponseRecorder {
	t.Helper()
	var calls int
	h := &HTTPHandler{
		Store:           fetcher,
		Files:           NewFileBinding(refs, namespaces(map[string]string{"form-step": "form"}, &calls), fixedRenderConfig(fetcher.renderConfig)),
		CanAct:          mayAct,
		MaxRequestBytes: 1024,
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+testTaskID+"/steps/"+stepID+"/draft", strings.NewReader(body))
	req.SetPathValue("id", testTaskID)
	req.SetPathValue("stepId", stepID)
	req = asCaller(req, p)
	recorder := httptest.NewRecorder()
	h.HandleSaveDraft(recorder, req)
	return recorder
}

func TestHandleSaveDraft_RejectsBadRequests(t *testing.T) {
	refs := newFakeFileRefs()
	alicesRef, _ := refs.Issue(userPrincipal("alice"), "k", readSubmit...)

	tests := []struct {
		name       string
		fetcher    *fakeTaskFetcher
		stepID     string
		body       string
		wantStatus int
	}{
		{"no step id", pendingFileTask(), "", `{"payload":{}}`, http.StatusBadRequest},
		{"a command: the step's template decides it", pendingFileTask(), "step-1", `{"command":"submit","payload":{}}`, http.StatusBadRequest},
		{"the reserved command key", pendingFileTask(), "step-1", `{"payload":{"__command":"submit"}}`, http.StatusBadRequest},
		{"trailing data", pendingFileTask(), "step-1", `{"payload":{}}{"payload":{}}`, http.StatusBadRequest},
		{"oversized", pendingFileTask(), "step-1", `{"payload":{"x":"` + strings.Repeat("a", 2048) + `"}}`, http.StatusRequestEntityTooLarge},
		{"missing task", &fakeTaskFetcher{}, "step-1", `{"payload":{}}`, http.StatusNotFound},
		{"step no longer active", pendingFileTask(), "step-0", `{"payload":{}}`, http.StatusConflict},
		{"someone else's file", pendingFileTask(), "step-1", `{"payload":{"invoice":"` + alicesRef + `"}}`, http.StatusForbidden},
		{"a raw storage key", pendingFileTask(), "step-1", `{"payload":{"invoice":"stored-invoice-key"}}`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := saveDraft(t, tt.fetcher, refs, tt.stepID, userPrincipal("bob"), tt.body)
			assert.Equal(t, tt.wantStatus, recorder.Code, recorder.Body.String())
		})
	}
}

func TestWriteCompletion_DraftNotEnabledIsABadRequest(t *testing.T) {
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/", nil)

	(&HTTPHandler{}).writeCompletion(recorder, req, fmt.Errorf("%w: step template %q", orchestrator.ErrDraftNotEnabled, "x"), nil, FileDiff{})

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Contains(t, recorder.Body.String(), errDraftNotEnabled)
}

// A step whose template names no one who may act is closed to everyone.
func TestWriteCompletion_StepNotGuardedIsForbidden(t *testing.T) {
	client, capture := audit.NewWithCapture()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)

	(&HTTPHandler{Audit: client}).writeCompletion(recorder, req, fmt.Errorf("%w: step template %q", orchestrator.ErrStepNotGuarded, "x"), nil, FileDiff{}, "taskId", "t1", "stepId", "s1")

	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Contains(t, recorder.Body.String(), errForbiddenTaskAction)
	recs := capture.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, audit.StatusFailure, recs[0].Status)
	assert.Equal(t, "step_not_guarded", recs[0].Metadata["error"])
	assert.Equal(t, "s1", recs[0].Metadata["stepId"])
}

// A plugin that refuses a call because the step moved on, such as a cancel for a payment that
// already settled, is a conflict and not a server fault.
func TestWriteCompletion_StepConflictIsAConflict(t *testing.T) {
	tests := map[string]error{
		"the sentinel itself":             orchestrator.ErrStepConflict,
		"wrapped as the manager wraps it": fmt.Errorf("resume step %q of task %s: %w", "s1", "t1", fmt.Errorf("%w: refused", orchestrator.ErrStepConflict)),
	}
	for name, err := range tests {
		t.Run(name, func(t *testing.T) {
			client, capture := audit.NewWithCapture()
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", nil)

			(&HTTPHandler{Audit: client}).writeCompletion(recorder, req, err, nil, FileDiff{}, "taskId", "t1", "stepId", "s1")

			assert.Equal(t, http.StatusConflict, recorder.Code)
			assert.Contains(t, recorder.Body.String(), errStepConflict)
			recs := capture.Records()
			require.Len(t, recs, 1)
			assert.Equal(t, audit.StatusFailure, recs[0].Status)
			assert.Equal(t, "step_conflict", recs[0].Metadata["error"])
		})
	}
}

func TestWriteCompletion_InvalidPayloadIsABadRequest(t *testing.T) {
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	invalid := &payloadschema.InvalidPayloadError{Violations: []payloadschema.Violation{
		{Path: "/outcome", Message: "missing property"},
	}}

	(&HTTPHandler{}).writeCompletion(recorder, req, fmt.Errorf("PRE_RESUME extension %q failed: %w", "payload_schema", invalid), nil, FileDiff{})

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Contains(t, recorder.Body.String(), errInvalidPayload)
	// The failing fields are logged, not sent to the caller.
	assert.NotContains(t, recorder.Body.String(), "/outcome")
}

// A reader of a step that declares no authz rule may not act on it, and that is not a
// failure to decide: nothing is logged. Any other error is logged and taken as no.
func TestHandler_CanAct(t *testing.T) {
	record := pendingFileTask().record
	for name, tc := range map[string]struct {
		err     error
		wantLog bool
	}{
		"step declares no authz rule": {err: fmt.Errorf("%w: step template %q", orchestrator.ErrStepNotGuarded, "form-step")},
		"failure to decide":           {err: errors.New("artifacts unavailable"), wantLog: true},
	} {
		t.Run(name, func(t *testing.T) {
			var logBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			h := &HTTPHandler{CanAct: func(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) { return false, tc.err }}

			assert.False(t, h.canAct(context.Background(), record, taskauthz.Input{Kind: taskauthz.KindUser}))
			assert.Equal(t, tc.wantLog, strings.Contains(logBuf.String(), "failed to decide"), logBuf.String())
		})
	}
}

// --- admitSubmitter ----------------------------------------------------------

// mayAct is a CanAct that lets every caller act.
func mayAct(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) { return true, nil }

// asCaller attaches p to req, with the authz input the routes' gate attaches for a user.
func asCaller(req *http.Request, p *authn.Principal) *http.Request {
	ctx := authn.ContextWithPrincipal(req.Context(), p)
	return req.WithContext(taskauthz.WithInput(ctx, taskauthz.Input{Kind: taskauthz.KindUser, UserID: p.UserID}))
}

// countingReader counts the bytes read from r, so a test can tell whether a body was read.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// The callback route names its task and step by a token, which only encodes UUIDs, so the
// admission tests use UUID ids on every route.
const (
	admitTaskID      = "6aad0417-9a6d-4407-9509-2e51d8fcae99"
	admitStepID      = "ca7ed707-1dba-43ca-94bf-10eddf00df3c"
	admitOtherStepID = "0d4f3c6e-1f52-4b1e-9a3c-6a4f0b9e2d11"
)

// admitTask is pendingFileTask under the admission tests' UUID ids.
func admitTask() *fakeTaskFetcher {
	f := pendingFileTask()
	f.record.TaskID = admitTaskID
	f.record.ActiveStepID = admitStepID
	return f
}

// callbackTask returns a callback token for admitTask's active step, and the task.
func callbackTask(t *testing.T) (string, *fakeTaskFetcher) {
	t.Helper()
	token, err := callbacktoken.Encode(admitTaskID, admitStepID)
	require.NoError(t, err)
	return token, admitTask()
}

// writeRoutes are the three routes that take a submission or a draft, each with how to
// address step stepID of task taskID on it.
var writeRoutes = []struct {
	name    string
	serve   func(h *HTTPHandler) http.HandlerFunc
	request func(t *testing.T, taskID, stepID string, body io.Reader) *http.Request
}{
	{
		name:  "complete",
		serve: func(h *HTTPHandler) http.HandlerFunc { return h.HandleCompleteTaskStep },
		request: func(_ *testing.T, taskID, stepID string, body io.Reader) *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+taskID+"/steps/"+stepID, body)
			req.SetPathValue("id", taskID)
			req.SetPathValue("stepId", stepID)
			return req
		},
	},
	{
		name:  "callback",
		serve: func(h *HTTPHandler) http.HandlerFunc { return h.HandleCompleteTaskStepByToken },
		request: func(t *testing.T, taskID, stepID string, body io.Reader) *http.Request {
			token, err := callbacktoken.Encode(taskID, stepID)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/callbacks/"+token, body)
			req.SetPathValue("token", token)
			return req
		},
	},
	{
		name:  "draft",
		serve: func(h *HTTPHandler) http.HandlerFunc { return h.HandleSaveDraft },
		request: func(_ *testing.T, taskID, stepID string, body io.Reader) *http.Request {
			req := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+taskID+"/steps/"+stepID+"/draft", body)
			req.SetPathValue("id", taskID)
			req.SetPathValue("stepId", stepID)
			return req
		},
	},
}

// A submission or draft that can't be taken is refused before its body is read: no
// caller identity, a task that does not exist or can't be read, a step the task has
// left, a step that declares no authz rule, or a caller who may not act on the step.
func TestWriteRoutes_RefuseBeforeReadingTheBody(t *testing.T) {
	refuse := func(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) { return false, nil }
	unguarded := func(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) {
		return false, fmt.Errorf("%w: step template %q", orchestrator.ErrStepNotGuarded, "form-step")
	}
	fail := func(context.Context, store.TaskRecord, taskauthz.Input) (bool, error) {
		return false, errors.New("artifacts unavailable")
	}
	tests := []struct {
		name       string
		fetcher    *fakeTaskFetcher
		stepID     string
		canAct     CanAct
		noCaller   bool
		wantStatus int
		wantError  string
	}{
		{"no caller identity", admitTask(), admitStepID, mayAct, true, http.StatusUnauthorized, "unauthenticated"},
		{"unknown task", &fakeTaskFetcher{}, admitStepID, mayAct, false, http.StatusNotFound, "task_not_found"},
		{"task can't be read", &fakeTaskFetcher{err: errors.New("db down")}, admitStepID, mayAct, false, http.StatusInternalServerError, "task_read_failed"},
		{"step no longer active", admitTask(), admitOtherStepID, mayAct, false, http.StatusConflict, "stale_step"},
		{"caller may not act", admitTask(), admitStepID, refuse, false, http.StatusForbidden, "forbidden"},
		{"step declares no authz rule", admitTask(), admitStepID, unguarded, false, http.StatusForbidden, "step_not_guarded"},
		{"may-act check fails", admitTask(), admitStepID, fail, false, http.StatusInternalServerError, "act_check_failed"},
		{"no may-act check", admitTask(), admitStepID, nil, false, http.StatusInternalServerError, "act_check_failed"},
	}
	for _, route := range writeRoutes {
		for _, tt := range tests {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				client, capture := audit.NewWithCapture()
				h := &HTTPHandler{Store: tt.fetcher, CanAct: tt.canAct, MaxRequestBytes: 1024, Audit: client}
				body := &countingReader{r: strings.NewReader(`{"command":"submit","payload":{}}`)}
				req := route.request(t, admitTaskID, tt.stepID, body)
				if !tt.noCaller {
					req = asCaller(req, userPrincipal("bob"))
				}
				rec := httptest.NewRecorder()

				route.serve(h)(rec, req)

				assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
				assert.Zero(t, body.n, "body bytes read")
				recs := capture.Records()
				require.Len(t, recs, 1)
				assert.Equal(t, audit.StatusFailure, recs[0].Status)
				assert.Equal(t, admitTaskID, recs[0].TargetID)
				assert.Equal(t, tt.wantError, recs[0].Metadata["error"])
				assert.Equal(t, tt.wantStatus, recs[0].Metadata["status"])
			})
		}
	}
}

// The may-act check decides on the input the routes' gate attached for the caller.
func TestWriteRoutes_AskCanActForTheCaller(t *testing.T) {
	for _, route := range writeRoutes {
		t.Run(route.name, func(t *testing.T) {
			var got taskauthz.Input
			var gotTask string
			canAct := func(_ context.Context, record store.TaskRecord, in taskauthz.Input) (bool, error) {
				got, gotTask = in, record.TaskID
				return false, nil
			}
			h := &HTTPHandler{Store: admitTask(), CanAct: canAct, MaxRequestBytes: 1024}
			req := route.request(t, admitTaskID, admitStepID, strings.NewReader(`{}`))
			req = req.WithContext(taskauthz.WithInput(req.Context(), taskauthz.Input{Kind: taskauthz.KindClient, ClientID: "REVIEWER_CLIENT"}))

			route.serve(h)(httptest.NewRecorder(), req)

			assert.Equal(t, taskauthz.KindClient, got.Kind)
			assert.Equal(t, "REVIEWER_CLIENT", got.ClientID)
			assert.Equal(t, admitTaskID, gotTask)
		})
	}
}

// Once admitted, a body over the limit is refused, and the refusal is audited.
func TestWriteRoutes_RefuseAnOversizedBodyOnceAdmitted(t *testing.T) {
	body := `{"payload":{"x":"` + strings.Repeat("a", 2048) + `"}}`
	for _, route := range writeRoutes {
		t.Run(route.name, func(t *testing.T) {
			client, capture := audit.NewWithCapture()
			h := &HTTPHandler{Store: admitTask(), CanAct: mayAct, MaxRequestBytes: 1024, Audit: client}
			req := asCaller(route.request(t, admitTaskID, admitStepID, strings.NewReader(body)), userPrincipal("bob"))
			rec := httptest.NewRecorder()

			route.serve(h)(rec, req)

			assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			recs := capture.Records()
			require.Len(t, recs, 1)
			assert.Equal(t, http.StatusRequestEntityTooLarge, recs[0].Metadata["status"])
		})
	}
}
