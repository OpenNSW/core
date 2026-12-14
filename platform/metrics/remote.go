// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package metrics

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/OpenNSW/core/remote"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

const remoteMetricsScope = "github.com/OpenNSW/core/platform/metrics/remote"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// NewRemoteTransportWrapper returns a remote.ManagerTransportWrapper that
// records outbound request counts and latencies on mp tagged by logical
// serviceID (remote.service), HTTP method, status code, and outcome class.
//
// Raw URLs, paths, and query strings are never attached as metric attributes.
// If baseWrap is non-nil (for example telemetry.Provider.Transport for trace
// propagation), it wraps the underlying transport before metrics recording.
// A nil mp uses a no-op meter provider.
func NewRemoteTransportWrapper(
	mp metric.MeterProvider,
	baseWrap func(http.RoundTripper) http.RoundTripper,
) (remote.ManagerTransportWrapper, error) {
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}

	meter := mp.Meter(remoteMetricsScope)

	reqCount, err := meter.Int64Counter(
		"nsw.remote.requests",
		metric.WithUnit("{request}"),
		metric.WithDescription("Number of outbound HTTP requests to registered remote services."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.remote.requests: %w", err)
	}

	reqDuration, err := meter.Float64Histogram(
		"nsw.remote.request.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of outbound HTTP requests to registered remote services."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.remote.request.duration: %w", err)
	}

	return func(serviceID string, base http.RoundTripper) http.RoundTripper {
		if base == nil {
			base = http.DefaultTransport
		}
		if baseWrap != nil {
			if wrapped := baseWrap(base); wrapped != nil {
				base = wrapped
			}
		}
		serviceAttr := attribute.String("remote.service", serviceID)

		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			start := time.Now()
			resp, err := base.RoundTrip(req)
			dur := time.Since(start).Seconds()

			method := req.Method
			if method == "" {
				method = http.MethodGet
			}

			attrs := []attribute.KeyValue{
				serviceAttr,
				attribute.String("http.request.method", method),
			}
			if err != nil || resp == nil {
				attrs = append(attrs, attribute.String("outcome", "transport_error"))
			} else {
				attrs = append(attrs,
					attribute.Int("http.response.status_code", resp.StatusCode),
					attribute.String("outcome", statusOutcome(resp.StatusCode)),
				)
			}

			opt := metric.WithAttributes(attrs...)
			reqCount.Add(req.Context(), 1, opt)
			reqDuration.Record(req.Context(), dur, opt)
			return resp, err
		})
	}, nil
}

// NewRemoteAuthErrorObserver returns a callback suitable for
// remote.WithManagerAuthErrorObserver that counts token-fetch failures by
// logical serviceID (remote.service). Raw error strings are never attached as
// metric attributes. A nil mp uses a no-op meter provider.
func NewRemoteAuthErrorObserver(mp metric.MeterProvider) (func(serviceID string, err error), error) {
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}

	meter := mp.Meter(remoteMetricsScope)

	authErrors, err := meter.Int64Counter(
		"nsw.remote.auth.errors",
		metric.WithUnit("{error}"),
		metric.WithDescription("Number of outbound service authentication token fetch failures."),
	)
	if err != nil {
		return nil, fmt.Errorf("metrics: create nsw.remote.auth.errors: %w", err)
	}

	bg := context.Background()
	return func(serviceID string, _ error) {
		authErrors.Add(bg, 1, metric.WithAttributes(
			attribute.String("remote.service", serviceID),
		))
	}, nil
}

func statusOutcome(code int) string {
	switch {
	case code >= 500:
		return "server_error"
	case code >= 400:
		return "client_error"
	default:
		return "ok"
	}
}
