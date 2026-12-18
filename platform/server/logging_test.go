// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/telemetry"
	"go.opentelemetry.io/otel"
	oteltrace "go.opentelemetry.io/otel/trace"

	nswaudit "github.com/OpenNSW/core/platform/audit"
)

func restoreStartupGlobals(t *testing.T) {
	t.Helper()
	logger := slog.Default()
	correlationID := httputil.CorrelationIDFunc
	tracer := otel.GetTracerProvider()
	meter := otel.GetMeterProvider()
	propagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		httputil.CorrelationIDFunc = correlationID
		if otel.GetTracerProvider() != tracer {
			otel.SetTracerProvider(tracer)
		}
		if otel.GetMeterProvider() != meter {
			otel.SetMeterProvider(meter)
		}
		if otel.GetTextMapPropagator() != propagator {
			otel.SetTextMapPropagator(propagator)
		}
	})
}

func TestErrorResponseCorrelationIDMatchesTraceID(t *testing.T) {
	restoreStartupGlobals(t)

	tel, err := telemetry.Start(context.Background(), telemetry.Config{})
	if err != nil {
		t.Fatalf("telemetry.Start: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	var logOutput bytes.Buffer
	configureLogging(slog.LevelInfo, &logOutput)

	var got httputil.ErrorResponse
	var traceID string

	h := tel.Handler("test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceID = telemetry.TraceID(r.Context())
		slog.InfoContext(r.Context(), "handling request")
		httputil.Error(w, r, http.StatusNotFound, "not found")
	}))

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/test", nil))

	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if traceID == "" {
		t.Fatal("middleware did not set a trace ID")
	}
	if got.CorrelationID != traceID {
		t.Fatalf("correlationId %q != trace_id %q", got.CorrelationID, traceID)
	}
	if hdr := w.Header().Get(telemetry.TraceIDHeader); hdr != traceID {
		t.Fatalf("%s = %q, want %q", telemetry.TraceIDHeader, hdr, traceID)
	}
	if !strings.Contains(logOutput.String(), "trace_id="+traceID) {
		t.Fatalf("log output missing trace_id=%s: %s", traceID, logOutput.String())
	}
}

func TestConfigureLoggingAddSourceTiedToDebugLevel(t *testing.T) {
	restoreStartupGlobals(t)

	var debugOutput bytes.Buffer
	configureLogging(slog.LevelDebug, &debugOutput)
	slog.Info("test message")
	if !strings.Contains(debugOutput.String(), "source=") {
		t.Errorf("expected source location at debug level, got: %s", debugOutput.String())
	}

	var infoOutput bytes.Buffer
	configureLogging(slog.LevelInfo, &infoOutput)
	slog.Info("test message")
	if strings.Contains(infoOutput.String(), "source=") {
		t.Errorf("expected no source location at info level, got: %s", infoOutput.String())
	}
}

type alwaysEnabledHandler struct {
	levels   *[]slog.Level
	attrs    *[]map[string]string
	traceIDs *[]string
	bound    map[string]string
}

func newAlwaysEnabledHandler() *alwaysEnabledHandler {
	levels := []slog.Level{}
	attrs := []map[string]string{}
	traceIDs := []string{}
	return &alwaysEnabledHandler{levels: &levels, attrs: &attrs, traceIDs: &traceIDs, bound: map[string]string{}}
}

func (h *alwaysEnabledHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *alwaysEnabledHandler) Handle(ctx context.Context, r slog.Record) error {
	*h.levels = append(*h.levels, r.Level)
	*h.traceIDs = append(*h.traceIDs, telemetry.TraceID(ctx))
	got := map[string]string{}
	for k, v := range h.bound {
		got[k] = v
	}
	r.Attrs(func(a slog.Attr) bool {
		got[a.Key] = a.Value.String()
		return true
	})
	*h.attrs = append(*h.attrs, got)
	return nil
}

func (h *alwaysEnabledHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	bound := map[string]string{}
	for k, v := range h.bound {
		bound[k] = v
	}
	for _, a := range attrs {
		bound[a.Key] = a.Value.String()
	}
	return &alwaysEnabledHandler{levels: h.levels, attrs: h.attrs, traceIDs: h.traceIDs, bound: bound}
}

func (h *alwaysEnabledHandler) WithGroup(string) slog.Handler { return h }

func TestConfigureLoggingExtrasHonorLogLevelAndSpanContext(t *testing.T) {
	restoreStartupGlobals(t)

	extra := newAlwaysEnabledHandler()
	configureLogging(slog.LevelInfo, io.Discard, extra)

	if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("debug enabled at info log level")
	}
	traceID, err := oteltrace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	if err != nil {
		t.Fatal(err)
	}
	ctx := oteltrace.ContextWithSpanContext(context.Background(), oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  oteltrace.SpanID{1},
	}))
	slog.DebugContext(ctx, "hidden")
	slog.InfoContext(ctx, "shown")

	if len(*extra.levels) != 1 || (*extra.levels)[0] != slog.LevelInfo {
		t.Fatalf("extra levels = %v, want [INFO]", *extra.levels)
	}
	if (*extra.traceIDs)[0] != traceID.String() {
		t.Fatalf("trace_id = %q, want %q", (*extra.traceIDs)[0], traceID.String())
	}
	if (*extra.attrs)[0]["category"] != "system" {
		t.Fatalf("category = %q, want system", (*extra.attrs)[0]["category"])
	}
}

func TestAuditExportBypassesLogLevel(t *testing.T) {
	restoreStartupGlobals(t)

	extra := newAlwaysEnabledHandler()
	sink := nswaudit.NewLogSink(slog.New(auditExportHandler(
		&Config{Server: HTTPConfig{LogLevel: slog.LevelWarn}},
		extra,
	)))
	sink.Write(context.Background(), nswaudit.Record{
		EventType:  nswaudit.EventTask,
		Action:     nswaudit.ActionUpdate,
		Status:     nswaudit.StatusSuccess,
		ActorType:  nswaudit.ActorMember,
		ActorID:    "u1",
		TargetType: nswaudit.TargetTask,
		TargetID:   "t1",
	})
	if len(*extra.attrs) != 1 || (*extra.attrs)[0]["category"] != nswaudit.Category {
		t.Fatalf("audit export records = %v, want 1 category=audit record", *extra.attrs)
	}
}

func TestLogAuditExportStatus(t *testing.T) {
	restoreStartupGlobals(t)

	var buf bytes.Buffer
	configureLogging(slog.LevelError, &buf)
	logAuditExportStatus(&Config{Server: HTTPConfig{LogLevel: slog.LevelError}}, false)
	if !strings.Contains(buf.String(), "otel log export is off") {
		t.Fatalf("export-off message dropped at error level: %s", buf.String())
	}

	buf.Reset()
	configureLogging(slog.LevelInfo, &buf)
	logAuditExportStatus(&Config{Server: HTTPConfig{LogLevel: slog.LevelInfo}}, true)
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning when export is on: %s", buf.String())
	}
}
