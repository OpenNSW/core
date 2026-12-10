// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package metrics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestNewTemporalMetricsHandler_RecordsTaggedCountersAndTimers(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	h := NewTemporalMetricsHandler(mp)
	workerMetrics := h.WithTags(map[string]string{
		"task_queue": "MICRO_WORKFLOW_QUEUE",
		"namespace":  "default",
	})

	workerMetrics.Counter("temporal_activity_execution_failed").Inc(2)
	workerMetrics.Timer("temporal_activity_schedule_to_start_latency").Record(250 * time.Millisecond)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	metricsByName := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			metricsByName[m.Name] = m
		}
	}

	counterMetric, ok := metricsByName["temporal_activity_execution_failed"]
	require.True(t, ok, "expected counter metric to be recorded")
	sum, ok := counterMetric.Data.(metricdata.Sum[int64])
	require.True(t, ok, "expected monotonic int64 sum")
	require.True(t, sum.IsMonotonic)
	require.Len(t, sum.DataPoints, 1)
	require.Equal(t, int64(2), sum.DataPoints[0].Value)
	tq, hasTQ := sum.DataPoints[0].Attributes.Value(attribute.Key("task_queue"))
	require.True(t, hasTQ)
	require.Equal(t, "MICRO_WORKFLOW_QUEUE", tq.AsString())

	_, hasTimer := metricsByName["temporal_activity_schedule_to_start_latency"]
	require.True(t, hasTimer, "expected timer metric to be recorded")
}

func TestNewTemporalMetricsHandler_NilProviderIsSafe(t *testing.T) {
	h := NewTemporalMetricsHandler(nil)
	require.NotNil(t, h)
	require.NotPanics(t, func() {
		h.Counter("temporal_request").Inc(1)
		h.Timer("temporal_request_latency").Record(time.Millisecond)
	})
}
