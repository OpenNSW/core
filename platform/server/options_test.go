// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/taskflow/plugins"
	"github.com/OpenNSW/core/telemetry"
	"github.com/OpenNSW/core/uiprojector"

	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/payloadschema"
)

type stubSearchValidator struct{}

func (stubSearchValidator) Offers(context.Context, payloadschema.SearchQuery) (bool, error) {
	return true, nil
}

func TestDefaultBuildOptions(t *testing.T) {
	o := defaultBuildOptions(&Config{Otel: telemetry.Config{ServiceName: "custom-svc"}})
	if o.serviceName != "custom-svc" {
		t.Fatalf("serviceName = %q, want custom-svc", o.serviceName)
	}
	if o.serviceVersion != "dev" {
		t.Fatalf("serviceVersion = %q, want dev", o.serviceVersion)
	}
	if err := o.scopes.Validate(); err != nil {
		t.Fatalf("default scopes invalid: %v", err)
	}
	if !o.skipTraceFunc(httptest.NewRequest(http.MethodGet, "/health", nil)) {
		t.Fatal("default skipTraceFunc should skip GET /health")
	}

	fallback := defaultBuildOptions(nil)
	if fallback.serviceName != "platform-api" {
		t.Fatalf("nil config serviceName = %q, want platform-api", fallback.serviceName)
	}
}

func TestOptions(t *testing.T) {
	customScopes := DefaultScopes()
	customScopes.TaskRead = "custom:read"
	varNames := caseflow.VarNames{FlowID: "f", WorkflowID: "w", CaseID: "c", Input: "i", CallbackToken: "t"}

	o := defaultBuildOptions(nil)
	for _, opt := range []Option{
		WithServiceInfo("my-api", "1.2.3"),
		WithScopes(customScopes),
		WithPaymentGateways(map[string]payment.Factory{"gw": func(func(any) error) (payment.Gateway, error) { return nil, nil }}),
		WithPaymentRoutes(),
		WithCompanyRoutes(),
		WithCompanyWriteRoutes(),
		WithCaseRoutes(),
		WithClientFlowRoutes(varNames),
		WithSharedCaseAttributes([]string{"applicant"}),
		WithTaskPlugins(func(PluginDeps, *plugins.Registry) error { return nil }),
		WithUIProjectors(uiprojector.DefaultProjectors()...),
		WithSearchValidators(func(PluginDeps) payloadschema.SearchValidators {
			return payloadschema.SearchValidators{"hs": stubSearchValidator{}}
		}),
		WithCaseFlowSetup(func(ServiceDeps) error { return nil }),
		WithRoutes(func(RouteDeps) error { return nil }),
		WithHealthCheck("custom", func(context.Context) error { return nil }),
		WithCloser(func() error { return nil }),
	} {
		opt(&o)
	}

	if o.serviceName != "my-api" || o.serviceVersion != "1.2.3" {
		t.Fatalf("service info = (%q, %q), want (my-api, 1.2.3)", o.serviceName, o.serviceVersion)
	}
	if o.scopes.TaskRead != "custom:read" {
		t.Fatalf("scopes.TaskRead = %q, want custom:read", o.scopes.TaskRead)
	}
	if len(o.paymentGateways) != 1 {
		t.Fatalf("payment gateways not applied: gateways=%d", len(o.paymentGateways))
	}
	if !o.mountPaymentRoutes || !o.mountCompanyRoutes || !o.mountCompanyWrites || !o.mountCaseRoutes || !o.mountClientFlowRoutes {
		t.Fatal("expected route mount flags to be enabled")
	}
	if o.clientFlowVarNames != varNames {
		t.Fatalf("clientFlowVarNames = %+v, want %+v", o.clientFlowVarNames, varNames)
	}
	if len(o.sharedCaseAttrKeys) != 1 || len(o.taskPluginHooks) != 1 || len(o.uiProjectors) == 0 || len(o.searchValidatorHooks) != 1 {
		t.Fatal("expected workflow extension options to be recorded")
	}
	if len(o.caseFlowHooks) != 1 || len(o.routeHooks) != 1 || len(o.healthChecks) != 1 || len(o.closers) != 1 {
		t.Fatal("expected lifecycle extension options to be recorded")
	}
}

func TestRouteAuth_RequireOrder(t *testing.T) {
	var order []string
	auth := RouteAuth{
		RequireAuth: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, "auth")
				next.ServeHTTP(w, r)
			})
		},
		RequireScope: func(scope string) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					order = append(order, "scope:"+scope)
					next.ServeHTTP(w, r)
				})
			}
		},
	}

	h := auth.Require("task:read", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		order = append(order, "handler")
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if len(order) != 3 || order[0] != "auth" || order[1] != "scope:task:read" || order[2] != "handler" {
		t.Fatalf("middleware order = %v, want [auth scope:task:read handler]", order)
	}
}
