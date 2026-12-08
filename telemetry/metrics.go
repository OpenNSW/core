// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	otelruntime "go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

const dbMetricsScope = "github.com/OpenNSW/core/telemetry/db"

// StartRuntimeMetrics registers standard Go runtime metrics (goroutines,
// memory, GC) on mp. A nil mp uses a no-op meter provider.
func StartRuntimeMetrics(mp metric.MeterProvider) error {
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}
	return otelruntime.Start(otelruntime.WithMeterProvider(mp))
}

// StartRuntimeMetrics registers standard Go runtime metrics (goroutines,
// memory, GC) on p's meter provider. When metrics export is off, the provider
// is a no-op and no metrics are exported.
func (p *Provider) StartRuntimeMetrics() error {
	return StartRuntimeMetrics(p.MeterProvider())
}

// RegisterDBStats registers OpenTelemetry observable instruments reporting
// database/sql connection pool statistics on mp.
//
// poolName is attached as the db.client.connection.pool.name attribute and
// defaults to "default" when empty. A nil mp uses a no-op meter provider.
// The returned function unregisters the callback and should be called before
// closing db.
func RegisterDBStats(mp metric.MeterProvider, db *sql.DB, poolName string) (func() error, error) {
	if db == nil {
		return nil, errors.New("telemetry: db cannot be nil")
	}
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}
	return registerDBStats(mp, db.Stats, poolName)
}

// RegisterDBStats registers OpenTelemetry observable instruments reporting
// database/sql connection pool statistics on p's meter provider.
//
// poolName is attached as the db.client.connection.pool.name attribute and
// defaults to "default" when empty. The returned function unregisters the
// callback and should be called before closing db.
func (p *Provider) RegisterDBStats(db *sql.DB, poolName string) (func() error, error) {
	return RegisterDBStats(p.MeterProvider(), db, poolName)
}

func registerDBStats(mp metric.MeterProvider, statsFn func() sql.DBStats, poolName string) (func() error, error) {
	poolName = strings.TrimSpace(poolName)
	if poolName == "" {
		poolName = "default"
	}

	meter := mp.Meter(dbMetricsScope)

	connCount, err := meter.Int64ObservableUpDownCounter(
		"db.client.connection.count",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Number of connections in the pool, by state."),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: create db.client.connection.count: %w", err)
	}

	connMax, err := meter.Int64ObservableUpDownCounter(
		"db.client.connection.max",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Maximum number of open connections allowed by the pool."),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: create db.client.connection.max: %w", err)
	}

	waitCount, err := meter.Int64ObservableCounter(
		"db.client.connection.wait_count",
		metric.WithUnit("{wait}"),
		metric.WithDescription("Total number of connections waited for."),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: create db.client.connection.wait_count: %w", err)
	}

	waitDuration, err := meter.Float64ObservableCounter(
		"db.client.connection.wait_duration",
		metric.WithUnit("s"),
		metric.WithDescription("Total time blocked waiting for a new connection."),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: create db.client.connection.wait_duration: %w", err)
	}

	closedCount, err := meter.Int64ObservableCounter(
		"db.client.connection.closed",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Total number of connections closed by pool limits, by reason."),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: create db.client.connection.closed: %w", err)
	}

	poolAttr := attribute.String("db.client.connection.pool.name", poolName)
	usedOpts := metric.WithAttributes(poolAttr, attribute.String("db.client.connection.state", "used"))
	idleOpts := metric.WithAttributes(poolAttr, attribute.String("db.client.connection.state", "idle"))
	poolOpts := metric.WithAttributes(poolAttr)
	maxIdleOpts := metric.WithAttributes(poolAttr, attribute.String("reason", "max_idle"))
	maxIdleTimeOpts := metric.WithAttributes(poolAttr, attribute.String("reason", "max_idle_time"))
	maxLifetimeOpts := metric.WithAttributes(poolAttr, attribute.String("reason", "max_lifetime"))

	reg, err := meter.RegisterCallback(
		func(_ context.Context, o metric.Observer) error {
			s := statsFn()
			o.ObserveInt64(connCount, int64(s.InUse), usedOpts)
			o.ObserveInt64(connCount, int64(s.Idle), idleOpts)
			o.ObserveInt64(connMax, int64(s.MaxOpenConnections), poolOpts)
			o.ObserveInt64(waitCount, s.WaitCount, poolOpts)
			o.ObserveFloat64(waitDuration, s.WaitDuration.Seconds(), poolOpts)
			o.ObserveInt64(closedCount, s.MaxIdleClosed, maxIdleOpts)
			o.ObserveInt64(closedCount, s.MaxIdleTimeClosed, maxIdleTimeOpts)
			o.ObserveInt64(closedCount, s.MaxLifetimeClosed, maxLifetimeOpts)
			return nil
		},
		connCount, connMax, waitCount, waitDuration, closedCount,
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: register db stats callback: %w", err)
	}

	return reg.Unregister, nil
}
