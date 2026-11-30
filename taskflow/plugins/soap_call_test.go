// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OpenNSW/core/remote"
	"github.com/OpenNSW/core/taskflow/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const soapSecret = "secret-envelope-value"

// soapLogCapture swaps the default logger for a JSON one whose records the
// test can inspect, restoring the previous default on cleanup.
type soapLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func captureSOAPLogs(t *testing.T) *soapLogCapture {
	t.Helper()
	c := &soapLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(c, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

func (c *soapLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// records returns the soap_call records at level ("" for every level).
func (c *soapLogCapture) records(t *testing.T, level string) []map[string]any {
	t.Helper()
	c.mu.Lock()
	raw := c.buf.String()
	c.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		msg, _ := rec["msg"].(string)
		if strings.HasPrefix(msg, "soap_call:") && (level == "" || rec["level"] == level) {
			out = append(out, rec)
		}
	}
	return out
}

// fakeSOAPInterpreter builds a fixed envelope, or fails to, and records what
// it was handed.
type fakeSOAPInterpreter struct {
	buildErr error
	callErr  error
	resp     *remote.RawResponse
}

func (f *fakeSOAPInterpreter) BuildEnvelope(string, map[string]any) (string, error) {
	if f.buildErr != nil {
		return "", f.buildErr
	}
	return "<Envelope>" + soapSecret + "</Envelope>", nil
}

func (f *fakeSOAPInterpreter) Interpret(_ string, callErr error, resp *remote.RawResponse) (string, map[string]any) {
	f.callErr, f.resp = callErr, resp
	if callErr != nil {
		return "FAILED", map[string]any{"error": callErr.Error()}
	}
	return "DONE", map[string]any{"status": resp.StatusCode}
}

func soapManager(t *testing.T, url string) *remote.Manager {
	t.Helper()
	mgr := remote.NewManager()
	require.NoError(t, mgr.SetServices(remote.ServiceConfig{ID: "customs", URL: url, Timeout: "5s"}))
	return mgr
}

func soapService(t *testing.T, status int) *remote.Manager {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("<Envelope><Fault>" + soapSecret + "</Fault></Envelope>"))
	}))
	t.Cleanup(srv.Close)
	return soapManager(t, srv.URL)
}

func soapContext() PluginContext {
	return PluginContext{
		Context:         context.Background(),
		Record:          &store.TaskRecord{TaskID: "task-1"},
		OutputNamespace: "soap",
	}
}

const soapConfig = `{"service_id": "customs", "operation": "Submit", "path": "/ws?wsdl=secret-query-value"}`

func TestSOAPCall_LogsATransportFailureAtError(t *testing.T) {
	logs := captureSOAPLogs(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	interp := &fakeSOAPInterpreter{}
	ctx := soapContext()

	err := NewSOAPCallPlugin(soapManager(t, srv.URL), interp).Execute(ctx, json.RawMessage(soapConfig))

	require.NoError(t, err)
	require.Error(t, interp.callErr, "the interpreter still records the failure")
	assert.Equal(t, "FAILED", ctx.Record.State)

	errs := logs.records(t, "ERROR")
	require.Len(t, errs, 1)
	rec := errs[0]
	assert.Equal(t, "soap_call: call failed", rec["msg"])
	assert.Equal(t, "task-1", rec["task_id"])
	assert.Equal(t, "customs", rec["service_id"])
	assert.Equal(t, "Submit", rec["operation"])
	assert.Equal(t, http.MethodPost, rec["http.request.method"])
	assert.Equal(t, "/ws", rec["url.path"])
	assert.Equal(t, "transport", rec["error.type"])
	assert.NotContains(t, rec, "error")

	line, err := json.Marshal(logs.records(t, ""))
	require.NoError(t, err)
	assert.NotContains(t, string(line), "secret-query-value")
	assert.NotContains(t, string(line), soapSecret)
}

func TestSOAPCall_LogsAnEnvelopeBuildFailureAtError(t *testing.T) {
	logs := captureSOAPLogs(t)
	var called atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called.Store(true) }))
	t.Cleanup(srv.Close)
	interp := &fakeSOAPInterpreter{buildErr: errors.New("document incomplete")}

	err := NewSOAPCallPlugin(soapManager(t, srv.URL), interp).Execute(soapContext(), json.RawMessage(soapConfig))

	require.NoError(t, err)
	assert.False(t, called.Load(), "nothing is sent when the envelope cannot be built")
	assert.Equal(t, interp.buildErr, interp.callErr)
	errs := logs.records(t, "ERROR")
	require.Len(t, errs, 1)
	assert.Equal(t, "build", errs[0]["error.type"])
}

func TestSOAPCall_LogsNoErrorForAnAnsweredCall(t *testing.T) {
	// A SOAP fault arrives as an HTTP 500 with a body the interpreter reads,
	// so an answered call of any status is not a failed call.
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			logs := captureSOAPLogs(t)
			interp := &fakeSOAPInterpreter{}

			err := NewSOAPCallPlugin(soapService(t, status), interp).Execute(soapContext(), json.RawMessage(soapConfig))

			require.NoError(t, err)
			require.NoError(t, interp.callErr)
			assert.Empty(t, logs.records(t, "ERROR"))
			assert.Empty(t, logs.records(t, "WARN"))
			infos := logs.records(t, "INFO")
			require.Len(t, infos, 1)
			assert.EqualValues(t, status, infos[0]["status"])
		})
	}
}

func TestSOAPErrorType(t *testing.T) {
	cases := map[string]struct {
		err  error
		want string
	}{
		"timeout":           {remote.ErrTimeout, "timeout"},
		"deadline exceeded": {fmt.Errorf("call: %w", context.DeadlineExceeded), "timeout"},
		"canceled":          {fmt.Errorf("call: %w", context.Canceled), "canceled"},
		"transport":         {fmt.Errorf("%w: connection refused", remote.ErrRequestFailed), "transport"},
		"other":             {errors.New("remote: auth failed"), "_OTHER"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, soapErrorType(tc.err))
		})
	}
}

func TestSOAPPath(t *testing.T) {
	assert.Equal(t, "/ws", soapPath("/ws"))
	assert.Equal(t, "/ws", soapPath("/ws?wsdl"))
	assert.Equal(t, "/ws", soapPath("/ws#x"))
	assert.Equal(t, "", soapPath(""))
}

func TestSOAPPath_AbsoluteURLLogsOnlyThePath(t *testing.T) {
	assert.Equal(t, "/ws", soapPath("https://user:pass@customs.example:8443/ws?wsdl=x#frag"))
	assert.Equal(t, "/ws/Submit", soapPath("http://user:pass@customs.example/ws/Submit?token=x"))
	assert.Equal(t, "", soapPath("https://user:pass@customs.example?token=x"))
}

func TestSOAPPath_MalformedAbsoluteURLLogsNothingOfIt(t *testing.T) {
	// A non-numeric port fails to parse.
	raw := "https://user:pass@customs.example:bad-port/ws?token=x"

	assert.Equal(t, "", soapPath(raw))
}
