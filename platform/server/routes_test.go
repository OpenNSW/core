// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenNSW/core/cors"
	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/staticdata"
	corestorage "github.com/OpenNSW/core/storage"
	"github.com/OpenNSW/core/telemetry"

	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/catalog"
	"github.com/OpenNSW/core/platform/profile"
	"github.com/OpenNSW/core/platform/profile/company"
	nswstorage "github.com/OpenNSW/core/platform/storage"
	"github.com/OpenNSW/core/platform/tasks"
	"github.com/OpenNSW/core/platform/workflowadmin"
)

func TestMountHealthRoute(t *testing.T) {
	t.Run("all healthy", func(t *testing.T) {
		mux := http.NewServeMux()
		mountHealthRoute(mux, "svc-a", "1.2.3", []healthCheckEntry{
			{name: "db", check: func(context.Context) error { return nil }},
		})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var body healthResponse
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Status != "ok" || body.Service != "svc-a" || body.Version != "1.2.3" || len(body.UnhealthyComponents) != 0 {
			t.Fatalf("body = %+v", body)
		}
	})

	t.Run("unhealthy component", func(t *testing.T) {
		mux := http.NewServeMux()
		mountHealthRoute(mux, "svc-a", "1.2.3", []healthCheckEntry{
			{name: "db", check: func(context.Context) error { return errors.New("down") }},
			{name: "authn", check: func(context.Context) error { return nil }},
		})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		var body healthResponse
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Status != "error" || len(body.UnhealthyComponents) != 1 || body.UnhealthyComponents[0] != "db" {
			t.Fatalf("body = %+v", body)
		}
	})
}

func TestIsHealthProbe(t *testing.T) {
	tests := []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/health", true},
		{http.MethodHead, "/health", true},
		{http.MethodPost, "/health", false},
		{http.MethodGet, "/api/v1/health", false},
	}
	for _, tc := range tests {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if got := isHealthProbe(req); got != tc.want {
			t.Errorf("isHealthProbe(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestWrapHTTPHandler_TracesAndLogsMatchedRoute(t *testing.T) {
	restoreStartupGlobals(t)

	tel, err := telemetry.Start(context.Background(), telemetry.Config{})
	if err != nil {
		t.Fatalf("telemetry.Start: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	var logOutput bytes.Buffer
	configureLogging(slog.LevelInfo, &logOutput)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /api/v1/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	h := wrapHTTPHandler(tel, "test-api", &cors.Config{}, mux, isHealthProbe)

	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthRec.Code != http.StatusOK || healthRec.Header().Get(telemetry.TraceIDHeader) != "" || logOutput.Len() != 0 {
		t.Fatalf("health unexpected: status=%d trace=%q log=%q", healthRec.Code, healthRec.Header().Get(telemetry.TraceIDHeader), logOutput.String())
	}

	apiRec := httptest.NewRecorder()
	h.ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/v1/items/42", nil))
	if apiRec.Code != http.StatusNoContent {
		t.Fatalf("api status = %d, want 204", apiRec.Code)
	}
	traceID := apiRec.Header().Get(telemetry.TraceIDHeader)
	if len(traceID) != 32 {
		t.Fatalf("api %s = %q, want 32 hex chars", telemetry.TraceIDHeader, traceID)
	}
	logged := logOutput.String()
	for _, want := range []string{"category=system", "trace_id=" + traceID, `pattern="GET /api/v1/items/{id}"`} {
		if !strings.Contains(logged, want) {
			t.Errorf("systemlog missing %s; got: %s", want, logged)
		}
	}
}

type stubFileRefs struct{ nswstorage.FileRefs }

type stubMachineUploader struct{}

func (stubMachineUploader) Upload(context.Context, string, int64, string) (*corestorage.FileMetadata, error) {
	return &corestorage.FileMetadata{}, nil
}

func recordingAuth(seenScope *string, sawTaskAuthz *bool) RouteAuth {
	return RouteAuth{
		RequireAuth: func(next http.Handler) http.Handler { return next },
		RequireScope: func(scope string) func(http.Handler) http.Handler {
			return func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					*seenScope = scope
					w.WriteHeader(http.StatusTeapot)
				})
			}
		},
		TaskAuthz: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				*sawTaskAuthz = true
				next.ServeHTTP(w, r)
			})
		},
	}
}

func TestMountSharedRoutes_OptionalAndConditionalRoutes(t *testing.T) {
	sc := DefaultScopes()

	t.Run("mounts internal upload, company, and payment when enabled", func(t *testing.T) {
		var scope string
		var sawTask bool
		mux := http.NewServeMux()
		mountSharedRoutes(mux, sharedHandlers{
			task:          &tasks.HTTPHandler{},
			workflowAdmin: &workflowadmin.Handler{},
			staticData:    &staticdata.Handler{},
			profile:       &profile.Handler{},
			files:         nswstorage.NewFileHandler(nil, stubFileRefs{}, nswstorage.WithMachineUploads(stubMachineUploader{})),
			company:       &company.Handler{},
			companyWrite:  &company.Handler{},
			payment:       &payment.HTTPHandler{},
		}, recordingAuth(&scope, &sawTask), sc)

		checks := []struct {
			method, path, wantScope string
		}{
			{http.MethodGet, "/api/v1/tasks/t1", sc.TaskRead},
			{http.MethodPost, "/api/v1/tasks/t1/steps/s1", sc.TaskWrite},
			{http.MethodGet, "/api/v1/admin/cases/c1", sc.AdminRead},
			{http.MethodPost, "/api/v1/admin/workflows/w1/steps/s1/resolve", sc.AdminWrite},
			{http.MethodGet, "/api/v1/users/me", sc.ProfileRead},
			{http.MethodPost, "/api/v1/internal/storage", sc.StorageInternalWrite},
			{http.MethodGet, "/api/v1/companies", sc.CompanyRead},
			{http.MethodPost, "/api/v1/companies", sc.CompanyWrite},
			{http.MethodPatch, "/api/v1/companies/c1", sc.CompanyWrite},
			{http.MethodPost, "/api/v1/payments/gw/webhook", sc.PaymentWebhookProcess},
			{http.MethodPost, "/api/v1/payments/gw/validate", sc.PaymentWebhookValidate},
		}
		for _, tc := range checks {
			scope = ""
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != http.StatusTeapot || scope != tc.wantScope {
				t.Errorf("%s %s => status=%d scope=%q, want 418 scope=%q", tc.method, tc.path, rec.Code, scope, tc.wantScope)
			}
		}
	})

	t.Run("omits optional routes when handlers are absent", func(t *testing.T) {
		var scope string
		var sawTask bool
		mux := http.NewServeMux()
		mountSharedRoutes(mux, sharedHandlers{
			task:          &tasks.HTTPHandler{},
			workflowAdmin: &workflowadmin.Handler{},
			staticData:    &staticdata.Handler{},
			profile:       &profile.Handler{},
			files:         nswstorage.NewFileHandler(nil, stubFileRefs{}),
		}, recordingAuth(&scope, &sawTask), sc)

		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/api/v1/internal/storage"},
			{http.MethodGet, "/api/v1/companies"},
			{http.MethodPost, "/api/v1/companies"},
			{http.MethodPatch, "/api/v1/companies/c1"},
			{http.MethodPost, "/api/v1/payments/gw/webhook"},
		} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s => status=%d, want 404 when disabled", tc.method, tc.path, rec.Code)
			}
		}
	})

	t.Run("mounts company lookup without writes", func(t *testing.T) {
		var scope string
		var sawTask bool
		mux := http.NewServeMux()
		mountSharedRoutes(mux, sharedHandlers{
			task:          &tasks.HTTPHandler{},
			workflowAdmin: &workflowadmin.Handler{},
			staticData:    &staticdata.Handler{},
			profile:       &profile.Handler{},
			files:         nswstorage.NewFileHandler(nil, stubFileRefs{}),
			company:       &company.Handler{},
		}, recordingAuth(&scope, &sawTask), sc)

		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/api/v1/companies"},
			{http.MethodPatch, "/api/v1/companies/c1"},
		} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code == http.StatusTeapot {
				t.Errorf("%s %s reached a handler, want it unmounted", tc.method, tc.path)
			}
		}
	})
}

func TestMountCaseAndClientFlowRoutes(t *testing.T) {
	sc := DefaultScopes()
	var scope string
	var sawTask bool
	mux := http.NewServeMux()
	cat := &catalog.Catalog{
		Roles:   map[string]string{"officer": "Officer"},
		Clients: map[string]string{"hub": "HUB_CLIENT"},
	}
	clientFlows := caseflow.ClientFlows{
		Enabled: true,
		Workflows: []caseflow.ClientFlow{{
			ID:      "review",
			Clients: []string{"hub"},
		}},
	}
	mountCaseRoutes(mux, nil, cat, recordingAuth(&scope, &sawTask), sc)
	if err := mountClientFlowRoutes(mux, &caseflow.Service{}, clientFlows, caseflow.VarNames{}, cat, 1<<20, recordingAuth(&scope, &sawTask), sc); err != nil {
		t.Fatalf("mountClientFlowRoutes: %v", err)
	}
	for _, tc := range []struct{ method, path, wantScope string }{
		{http.MethodPost, "/api/v1/internal/cases/c1/flows", sc.WorkflowInject},
		{http.MethodGet, "/api/v1/cases", sc.CaseRead},
		{http.MethodGet, "/api/v1/cases/c1", sc.CaseRead},
	} {
		scope = ""
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusTeapot || scope != tc.wantScope {
			t.Errorf("%s %s => status=%d scope=%q, want 418 scope=%q", tc.method, tc.path, rec.Code, scope, tc.wantScope)
		}
	}
}
