// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenNSW/core/database"
	"github.com/OpenNSW/core/remote"
	"github.com/OpenNSW/core/telemetry"
	collectorlog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"
)

func TestBuild_NilConfig(t *testing.T) {
	app, err := Build(context.Background(), nil)
	if app != nil || err == nil {
		t.Fatalf("Build(nil) = (%v, %v), want error", app, err)
	}
}

func TestBuild_InvalidScopes(t *testing.T) {
	app, err := Build(context.Background(), &Config{}, WithScopes(Scopes{TaskRead: "custom:read"}))
	if app != nil || err == nil || !strings.Contains(err.Error(), "invalid scopes") {
		t.Fatalf("Build(invalid scopes) = (%v, %v), want invalid scopes error", app, err)
	}
}

func TestBuildExportsStartupLogsBeforeReturningDatabaseFailure(t *testing.T) {
	restoreStartupGlobals(t)
	var mu sync.Mutex
	var records []*logspb.LogRecord
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/logs" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var request collectorlog.ExportLogsServiceRequest
			if err := proto.Unmarshal(body, &request); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			for _, resource := range request.GetResourceLogs() {
				for _, scope := range resource.GetScopeLogs() {
					records = append(records, scope.GetLogRecords()...)
				}
			}
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collector.Close()

	cfg := &Config{
		Database: database.Config{Postgres: &database.PostgresConfig{}},
		Otel:     telemetry.Config{Endpoint: collector.URL, ServiceName: "startup-test"},
	}
	app, err := Build(context.Background(), cfg)
	if app != nil || err == nil || !strings.Contains(err.Error(), "unsupported database driver") {
		t.Fatalf("Build = (%v, %v), want database driver failure", app, err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := map[string]bool{
		"configuration loaded successfully": false,
		"CORS configuration":                false,
		"server configuration":              false,
		"failed to bootstrap application":   false,
	}
	for _, record := range records {
		message := record.GetBody().GetStringValue()
		if _, ok := want[message]; !ok {
			continue
		}
		want[message] = true
		attrs := map[string]string{}
		for _, attr := range record.GetAttributes() {
			attrs[attr.GetKey()] = attr.GetValue().GetStringValue()
		}
		if attrs["category"] != "system" {
			t.Errorf("%q category = %q, want system", message, attrs["category"])
		}
	}
	for message, found := range want {
		if !found {
			t.Errorf("startup log %q was not exported before Build returned", message)
		}
	}
}

func TestBuildFailureWithoutTelemetry(t *testing.T) {
	restoreStartupGlobals(t)
	for _, endpoint := range []string{"", ":invalid"} {
		t.Run(endpoint, func(t *testing.T) {
			cfg := &Config{
				Database: database.Config{Postgres: &database.PostgresConfig{}},
				Otel:     telemetry.Config{Endpoint: endpoint, ServiceName: "startup-test"},
			}
			app, err := Build(context.Background(), cfg)
			if app != nil || err == nil {
				t.Fatalf("Build = (%v, %v), want startup failure", app, err)
			}
			want := "failed to connect to database"
			if endpoint != "" {
				want = "failed to start telemetry"
			}
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("Build error = %v, want %q", err, want)
			}
		})
	}
}

func TestBuildFailureWithUnavailableCollector(t *testing.T) {
	restoreStartupGlobals(t)
	attempted := make(chan struct{}, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/logs" {
			select {
			case attempted <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer collector.Close()

	cfg := &Config{
		Database: database.Config{Postgres: &database.PostgresConfig{}},
		Otel:     telemetry.Config{Endpoint: collector.URL, ServiceName: "startup-test"},
	}
	start := time.Now()
	app, err := Build(context.Background(), cfg)
	if app != nil || err == nil || !strings.Contains(err.Error(), "unsupported database driver") {
		t.Fatalf("Build = (%v, %v), want database failure", app, err)
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Errorf("Build took %v with unavailable collector; want <= 6s", elapsed)
	}
	select {
	case <-attempted:
	default:
		t.Error("startup logs were not sent to collector")
	}
}

func TestNewHTTPServerAndLogRequestLimit(t *testing.T) {
	srv := newHTTPServer(HTTPConfig{
		Port:              9090,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       7 * time.Second,
		WriteTimeout:      9 * time.Second,
		IdleTimeout:       11 * time.Second,
	}, http.NewServeMux())
	if srv.Addr != ":9090" || srv.ReadHeaderTimeout != 2*time.Second || srv.IdleTimeout != 11*time.Second {
		t.Fatalf("unexpected server config: %+v", srv)
	}

	restoreStartupGlobals(t)
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	logRequestLimit(HTTPConfig{MaxRequestBytes: RecommendedMaxRequestBytes})
	if buf.Len() != 0 {
		t.Fatalf("warned at recommended limit: %s", buf.String())
	}
	logRequestLimit(HTTPConfig{MaxRequestBytes: RecommendedMaxRequestBytes + 1})
	if !strings.Contains(buf.String(), "server.maxRequestBytes is above the recommended limit") {
		t.Fatalf("expected warning above limit, got: %s", buf.String())
	}
}

func TestAppCloseNilSafe(t *testing.T) {
	var a *App
	if err := a.Close(); err != nil {
		t.Fatalf("nil App.Close() = %v", err)
	}
	if err := (&App{}).Close(); err != nil {
		t.Fatalf("empty App.Close() = %v", err)
	}
	wantErr := errors.New("boom")
	if err := (&App{close: func() error { return wantErr }}).Close(); !errors.Is(err, wantErr) {
		t.Fatalf("App.Close() = %v, want %v", err, wantErr)
	}
}

func TestNewRemoteManager_NilAndStartedTelemetry(t *testing.T) {
	restoreStartupGlobals(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	t.Run("nil provider works with no-op metrics", func(t *testing.T) {
		mgr, err := newRemoteManager(nil)
		if err != nil {
			t.Fatalf("newRemoteManager(nil): %v", err)
		}
		if err := mgr.SetServices(remote.ServiceConfig{ID: "partner-api", URL: srv.URL}); err != nil {
			t.Fatalf("SetServices: %v", err)
		}
		var resp map[string]bool
		if err := mgr.Call(context.Background(), "partner-api", remote.Request{Method: http.MethodGet, Path: "/ping"}, &resp); err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !resp["ok"] {
			t.Fatalf("resp = %v, want ok=true", resp)
		}
	})

	t.Run("started provider propagates traceparent and calls service", func(t *testing.T) {
		var sawTraceparent string
		traceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawTraceparent = r.Header.Get("Traceparent")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(traceSrv.Close)

		tel, err := telemetry.Start(context.Background(), telemetry.Config{ServiceName: "platform-server-test"})
		if err != nil {
			t.Fatalf("telemetry.Start: %v", err)
		}
		t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

		mgr, err := newRemoteManager(tel)
		if err != nil {
			t.Fatalf("newRemoteManager(tel): %v", err)
		}
		if err := mgr.SetServices(remote.ServiceConfig{ID: "partner-api", URL: traceSrv.URL}); err != nil {
			t.Fatalf("SetServices: %v", err)
		}
		var resp map[string]bool
		if err := mgr.Call(context.Background(), "partner-api", remote.Request{Method: http.MethodGet, Path: "/ping"}, &resp); err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !resp["ok"] {
			t.Fatalf("resp = %v, want ok=true", resp)
		}
		if sawTraceparent == "" {
			t.Fatal("expected telemetry.Provider.Transport to inject W3C traceparent")
		}
	})
}
