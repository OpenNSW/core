// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package metrics

import (
	"log/slog"

	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.temporal.io/sdk/client"
	sdkotel "go.temporal.io/sdk/contrib/opentelemetry"
)

const temporalMetricsScope = "github.com/OpenNSW/core/platform/metrics/temporal"

// NewTemporalMetricsHandler returns a Temporal SDK client.MetricsHandler backed
// by mp, suitable for temporal.WithMetricsHandler.
//
// Temporal automatically tags worker metrics with task_queue, namespace,
// workflow_type, and activity_type, so workers sharing one Temporal client
// remain distinguishable by queue. Monotonic counters are enabled so exporters
// emit standard monotonic sums, and meter errors are logged rather than
// panicking. A nil mp uses a no-op meter provider.
func NewTemporalMetricsHandler(mp metric.MeterProvider) client.MetricsHandler {
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}

	return sdkotel.NewMetricsHandler(sdkotel.MetricsHandlerOptions{
		Meter:                mp.Meter(temporalMetricsScope),
		UseMonotonicCounters: true,
		OnError: func(err error) {
			slog.Warn("temporal metrics error", "error", err)
		},
	})
}
