// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"net/http"

	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/taskflow/plugins"
	"github.com/OpenNSW/core/uiprojector"

	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/payloadschema"
)

// Option configures Build.
type Option func(*buildOptions)

type healthCheckEntry struct {
	name  string
	check func(context.Context) error
}

type buildOptions struct {
	serviceName           string
	serviceVersion        string
	scopes                Scopes
	paymentGateways       map[string]payment.Factory
	mountPaymentRoutes    bool
	mountCompanyRoutes    bool
	mountCompanyWrites    bool
	mountCaseRoutes       bool
	mountClientFlowRoutes bool
	clientFlowVarNames    caseflow.VarNames
	sharedCaseAttrKeys    []string
	taskPluginHooks       []func(PluginDeps, *plugins.Registry) error
	uiProjectors          []uiprojector.Projector
	searchValidatorHooks  []func(PluginDeps) payloadschema.SearchValidators
	caseFlowHooks         []func(ServiceDeps) error
	routeHooks            []func(RouteDeps) error
	healthChecks          []healthCheckEntry
	closers               []func() error
	skipTraceFunc         func(*http.Request) bool
}

func defaultBuildOptions(cfg *Config) buildOptions {
	name := "platform-api"
	if cfg != nil && cfg.Otel.ServiceName != "" {
		name = cfg.Otel.ServiceName
	}
	return buildOptions{
		serviceName:    name,
		serviceVersion: "dev",
		scopes:         DefaultScopes(),
		skipTraceFunc:  isHealthProbe,
	}
}

func isHealthProbe(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/health"
}

// WithServiceInfo sets the service name and version reported on GET /health
// and used as the HTTP telemetry operation name.
func WithServiceInfo(name, version string) Option {
	return func(o *buildOptions) {
		if name != "" {
			o.serviceName = name
		}
		if version != "" {
			o.serviceVersion = version
		}
	}
}

// WithScopes overrides the OAuth2 scope names required by built-in platform
// routes.
func WithScopes(s Scopes) Option {
	return func(o *buildOptions) {
		o.scopes = s
	}
}

// WithPaymentGateways registers host payment gateway factories with
// core/payment's registry.
func WithPaymentGateways(factories map[string]payment.Factory) Option {
	return func(o *buildOptions) {
		if o.paymentGateways == nil {
			o.paymentGateways = make(map[string]payment.Factory, len(factories))
		}
		for id, f := range factories {
			o.paymentGateways[id] = f
		}
	}
}

// WithPaymentRoutes mounts the payment gateway webhook and reference-validation
// routes (/api/v1/payments/{gatewayId}/webhook and /validate) when payment
// methods are configured.
func WithPaymentRoutes() Option {
	return func(o *buildOptions) {
		o.mountPaymentRoutes = true
	}
}

// WithCompanyRoutes mounts the company lookup route (GET /api/v1/companies).
func WithCompanyRoutes() Option {
	return func(o *buildOptions) {
		o.mountCompanyRoutes = true
	}
}

// WithCompanyWriteRoutes mounts the company create and update routes
// (POST /api/v1/companies and PATCH /api/v1/companies/{id}). A deployment with its own
// rules for these leaves this option out and mounts its own routes through WithRoutes.
func WithCompanyWriteRoutes() Option {
	return func(o *buildOptions) {
		o.mountCompanyWrites = true
	}
}

// WithCaseRoutes mounts the generic case read routes (GET /api/v1/cases and
// GET /api/v1/cases/{id}).
func WithCaseRoutes() Option {
	return func(o *buildOptions) {
		o.mountCaseRoutes = true
	}
}

// WithClientFlowRoutes mounts the client flow injection route
// (POST /api/v1/internal/cases/{caseId}/flows).
func WithClientFlowRoutes(varNames caseflow.VarNames) Option {
	return func(o *buildOptions) {
		o.mountClientFlowRoutes = true
		o.clientFlowVarNames = varNames
	}
}

// WithSharedCaseAttributes sets the cases.attributes keys that EXTERNAL_REVIEW
// forwards to downstream agencies.
func WithSharedCaseAttributes(keys []string) Option {
	return func(o *buildOptions) {
		o.sharedCaseAttrKeys = append([]string(nil), keys...)
	}
}

// WithTaskPlugins registers a hook invoked before the task workflow worker
// starts to register host-specific task plugins.
func WithTaskPlugins(fn func(PluginDeps, *plugins.Registry) error) Option {
	return func(o *buildOptions) {
		if fn != nil {
			o.taskPluginHooks = append(o.taskPluginHooks, fn)
		}
	}
}

// WithUIProjectors appends host-specific UI projectors after the platform's
// built-in projectors.
func WithUIProjectors(projectors ...uiprojector.Projector) Option {
	return func(o *buildOptions) {
		o.uiProjectors = append(o.uiProjectors, projectors...)
	}
}

// WithSearchValidators registers a hook that supplies host x-search validators
// for form payload schema validation, merged on top of the built-in
// "static-data" validator.
func WithSearchValidators(fn func(PluginDeps) payloadschema.SearchValidators) Option {
	return func(o *buildOptions) {
		if fn != nil {
			o.searchValidatorHooks = append(o.searchValidatorHooks, fn)
		}
	}
}

// WithCaseFlowSetup registers a hook invoked after the task manager is built
// and before the parent workflow worker starts, so host services can register
// caseflow callbacks before any workflow completes.
func WithCaseFlowSetup(fn func(ServiceDeps) error) Option {
	return func(o *buildOptions) {
		if fn != nil {
			o.caseFlowHooks = append(o.caseFlowHooks, fn)
		}
	}
}

// WithRoutes registers a hook invoked during HTTP route setup to mount
// host-specific routes on the shared ServeMux.
func WithRoutes(fn func(RouteDeps) error) Option {
	return func(o *buildOptions) {
		if fn != nil {
			o.routeHooks = append(o.routeHooks, fn)
		}
	}
}

// WithHealthCheck adds a component health check evaluated by GET /health.
func WithHealthCheck(name string, check func(context.Context) error) Option {
	return func(o *buildOptions) {
		if name != "" && check != nil {
			o.healthChecks = append(o.healthChecks, healthCheckEntry{name: name, check: check})
		}
	}
}

// WithCloser registers a cleanup function invoked at the start of App.Close
// (in LIFO order) before platform resources shut down.
func WithCloser(fn func() error) Option {
	return func(o *buildOptions) {
		if fn != nil {
			o.closers = append(o.closers, fn)
		}
	}
}
