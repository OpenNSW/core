// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package tasktypes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OpenNSW/core/remote"
	"github.com/OpenNSW/core/taskflow/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	secretQueryValue = "secret-query-value"
	secretBodyValue  = "secret-body-value"
)

// apiLogCapture swaps the default logger for a JSON one whose records the
// test can inspect, restoring the previous default on cleanup.
type apiLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func captureAPILogs(t *testing.T) *apiLogCapture {
	t.Helper()
	c := &apiLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(c, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

func (c *apiLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// records returns the records whose message starts with prefix.
func (c *apiLogCapture) records(t *testing.T, prefix string) []map[string]any {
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
		if msg, _ := rec["msg"].(string); strings.HasPrefix(msg, prefix) {
			out = append(out, rec)
		}
	}
	return out
}

// atLevel returns the records at level.
func atLevel(recs []map[string]any, level string) []map[string]any {
	var out []map[string]any
	for _, rec := range recs {
		if rec["level"] == level {
			out = append(out, rec)
		}
	}
	return out
}

// queryInterpreter sends a secret in the query string, accepts a call only
// when the service answers ok=true, and records the call error's text.
type queryInterpreter struct{}

func (queryInterpreter) BuildRequest(map[string]any) remote.Body { return nil }

func (queryInterpreter) BuildQuery(map[string]any) url.Values {
	return url.Values{"token": {secretQueryValue}}
}

func (queryInterpreter) Interpret(callErr error, resp map[string]any) (bool, map[string]any) {
	if callErr != nil {
		return false, map[string]any{"error": callErr.Error()}
	}
	ok, _ := resp["ok"].(bool)
	return ok, map[string]any{"ok": ok}
}

// partsErrInterpreter fails to assemble its multipart body with err.
type partsErrInterpreter struct {
	queryInterpreter
	err error
}

func (p partsErrInterpreter) BuildParts(context.Context, map[string]any) ([]remote.Part, error) {
	return nil, p.err
}

func newAPIService(t *testing.T, handler http.HandlerFunc) *remote.Manager {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	mgr := remote.NewManager()
	require.NoError(t, mgr.SetServices(remote.ServiceConfig{ID: "agency", URL: srv.URL, Timeout: "5s"}))
	return mgr
}

func apiCallContext() pluginContext {
	return pluginContext{
		Context:         context.Background(),
		Record:          &store.TaskRecord{TaskID: "task-1", Data: map[string]any{}},
		Inputs:          map[string]any{},
		OutputNamespace: "call",
	}
}

const apiCallTestConfig = `{"service_id": "agency", "method": "GET", "path": "/lookup", "retain_state": true}`

func TestAPICall_LogsANonSuccessStatusAtError(t *testing.T) {
	logs := captureAPILogs(t)
	mgr := newAPIService(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, `{"detail": %q}`, secretBodyValue)
	})
	ctx := apiCallContext()

	err := NewAPICallPluginWithInterpreter(mgr, queryInterpreter{}).Execute(ctx, json.RawMessage(apiCallTestConfig))

	require.NoError(t, err)
	// The interpreter still records the outcome.
	assert.Contains(t, ctx.Record.Data["call"], "error")

	recs := logs.records(t, "api_call:")
	errs := atLevel(recs, "ERROR")
	require.Len(t, errs, 1)
	rec := errs[0]
	assert.Equal(t, "api_call: request failed", rec["msg"])
	assert.Equal(t, "task-1", rec["taskId"])
	assert.Equal(t, "agency", rec["serviceId"])
	assert.Equal(t, http.MethodGet, rec["http.request.method"])
	assert.Equal(t, "/lookup", rec["url.path"])
	assert.EqualValues(t, http.StatusBadGateway, rec["http.response.status_code"])
	assert.Equal(t, "502", rec["error.type"])
	assert.Empty(t, atLevel(recs, "WARN"))

	line, err := json.Marshal(recs)
	require.NoError(t, err)
	assert.NotContains(t, string(line), secretQueryValue)
	assert.NotContains(t, string(line), secretBodyValue)
}

func TestAPICall_LogsATransportFailureAtError(t *testing.T) {
	logs := captureAPILogs(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	mgr := remote.NewManager()
	require.NoError(t, mgr.SetServices(remote.ServiceConfig{ID: "agency", URL: srv.URL, Timeout: "5s"}))
	ctx := apiCallContext()

	err := NewAPICallPluginWithInterpreter(mgr, queryInterpreter{}).Execute(ctx, json.RawMessage(apiCallTestConfig))

	require.NoError(t, err)
	recs := logs.records(t, "api_call:")
	errs := atLevel(recs, "ERROR")
	require.Len(t, errs, 1)
	assert.Equal(t, "transport", errs[0]["error.type"])
	assert.NotContains(t, errs[0], "http.response.status_code")

	line, err := json.Marshal(recs)
	require.NoError(t, err)
	assert.NotContains(t, string(line), secretQueryValue)
}

func TestAPICall_LogsAMultipartBuildFailureAtError(t *testing.T) {
	// A build error reads "build" whatever it wraps: a storage timeout while
	// fetching an attachment is not a timeout of the call.
	cases := map[string]error{
		"plain":           errors.New("attachment missing"),
		"wrapped timeout": fmt.Errorf("fetch attachment: %w", context.DeadlineExceeded),
		"remote timeout":  fmt.Errorf("fetch attachment: %w", remote.ErrTimeout),
	}
	for name, buildErr := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureAPILogs(t)
			var called atomic.Bool
			mgr := newAPIService(t, func(w http.ResponseWriter, _ *http.Request) { called.Store(true) })
			ctx := apiCallContext()

			err := NewAPICallPluginWithInterpreter(mgr, partsErrInterpreter{err: buildErr}).Execute(ctx,
				json.RawMessage(`{"service_id": "agency", "method": "GET", "path": "/submit?draft=1"}`))

			require.NoError(t, err)
			assert.False(t, called.Load(), "nothing is sent when the body cannot be built")
			assert.Equal(t, map[string]any{"error": buildErr.Error()}, ctx.Record.Data["call"],
				"the interpreter receives the build error as the call's error")
			errs := atLevel(logs.records(t, "api_call:"), "ERROR")
			require.Len(t, errs, 1)
			assert.Equal(t, http.MethodPost, errs[0]["http.request.method"])
			assert.Equal(t, "/submit", errs[0]["url.path"])
			assert.Equal(t, "build", errs[0]["error.type"])
			assert.NotContains(t, errs[0], "http.response.status_code")
		})
	}
}

func TestAPICall_LogsNoErrorForAnAcceptedCall(t *testing.T) {
	logs := captureAPILogs(t)
	mgr := newAPIService(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok": true}`))
	})
	ctx := apiCallContext()

	err := NewAPICallPluginWithInterpreter(mgr, queryInterpreter{}).Execute(ctx, json.RawMessage(apiCallTestConfig))

	require.NoError(t, err)
	recs := logs.records(t, "")
	assert.Empty(t, atLevel(recs, "ERROR"))
	assert.Empty(t, atLevel(recs, "WARN"))
	assert.Len(t, atLevel(logs.records(t, "api_call: request accepted"), "INFO"), 1)
}

func TestAPICall_LogsARejectedAnswerAtWarn(t *testing.T) {
	logs := captureAPILogs(t)
	mgr := newAPIService(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok": false}`))
	})
	ctx := apiCallContext()

	err := NewAPICallPluginWithInterpreter(mgr, queryInterpreter{}).Execute(ctx, json.RawMessage(apiCallTestConfig))

	require.NoError(t, err)
	recs := logs.records(t, "")
	assert.Empty(t, atLevel(recs, "ERROR"))
	warns := atLevel(recs, "WARN")
	require.Len(t, warns, 1)
	assert.Equal(t, "api_call: request not accepted", warns[0]["msg"])
}

func TestCallErrorType(t *testing.T) {
	var syntaxErr *json.SyntaxError
	decodeErr := json.Unmarshal([]byte("{"), &map[string]any{})
	require.ErrorAs(t, decodeErr, &syntaxErr)

	cases := map[string]struct {
		err  error
		want string
	}{
		"timeout":           {remote.ErrTimeout, "timeout"},
		"deadline exceeded": {fmt.Errorf("call: %w", context.DeadlineExceeded), "timeout"},
		"canceled":          {fmt.Errorf("call: %w", context.Canceled), "canceled"},
		"transport":         {fmt.Errorf("%w: connection refused", remote.ErrRequestFailed), "transport"},
		"decode":            {fmt.Errorf("remote: failed to decode response: %w", decodeErr), "decode"},
		"wrong type":        {&json.UnmarshalTypeError{Value: "string"}, "decode"},
		"empty body":        {fmt.Errorf("remote: failed to decode response: %w", io.EOF), "decode"},
		"truncated body":    {fmt.Errorf("remote: failed to decode response: %w", io.ErrUnexpectedEOF), "decode"},
		"transport and EOF": {fmt.Errorf("%w: %w", remote.ErrRequestFailed, io.EOF), "transport"},
		"timeout and EOF":   {fmt.Errorf("%w: %w", remote.ErrTimeout, io.ErrUnexpectedEOF), "timeout"},
		"other":             {errors.New("remote: auth failed"), "_OTHER"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, callErrorType(tc.err))
		})
	}
}

func TestCallErrorAttrs_RemoteErrorCarriesOnlyTheStatus(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &remote.RemoteError{StatusCode: 404, Message: secretBodyValue, Wrapped: remote.ErrNotFound})

	assert.Equal(t, []any{"http.response.status_code", 404, "error.type", "404"}, callErrorAttrs(err))
}

func TestPathOnly(t *testing.T) {
	assert.Equal(t, "/a/b", pathOnly("/a/b"))
	assert.Equal(t, "/a/b", pathOnly("/a/b?token=x"))
	assert.Equal(t, "/a", pathOnly("/a#frag"))
	assert.Equal(t, "", pathOnly("?x=1"))
	assert.Equal(t, "", pathOnly(""))
}

func TestPathOnly_AbsoluteURLLogsOnlyThePath(t *testing.T) {
	assert.Equal(t, "/a/b", pathOnly("https://user:pass@agency.example:8443/a/b?token=x#frag"))
	assert.Equal(t, "/a", pathOnly("http://user:pass@agency.example/a?token=x"))
	assert.Equal(t, "", pathOnly("https://user:pass@agency.example?token=x"))
}

func TestPathOnly_MalformedAbsoluteURLLogsNothingOfIt(t *testing.T) {
	// A non-numeric port fails to parse.
	raw := "https://user:pass@agency.example:bad-port/a?token=x"

	assert.Equal(t, "", pathOnly(raw))
}
