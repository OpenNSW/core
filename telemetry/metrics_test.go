// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package telemetry

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestMeterProviderHandlesNilAndDisabled(t *testing.T) {
	var nilProvider *Provider
	if nilProvider.MeterProvider() == nil {
		t.Fatal("nil Provider.MeterProvider() returned nil")
	}

	p, err := Start(t.Context(), Config{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })

	if p.MeterProvider() == nil {
		t.Fatal("disabled Provider.MeterProvider() returned nil")
	}
}

func TestStartRuntimeMetricsRecordsGoMetrics(t *testing.T) {
	p, reader, _ := testProvider(t)
	if err := p.StartRuntimeMetrics(); err != nil {
		t.Fatalf("StartRuntimeMetrics: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	var foundGoMetric bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if strings.HasPrefix(m.Name, "go.") || strings.HasPrefix(m.Name, "runtime.") {
				foundGoMetric = true
			}
		}
	}
	if !foundGoMetric {
		t.Fatal("expected Go runtime metrics to be collected")
	}
}

func TestRegisterDBStatsRejectsNilDB(t *testing.T) {
	p, _, _ := testProvider(t)
	if _, err := p.RegisterDBStats(nil, "primary"); err == nil {
		t.Fatal("expected error for nil db")
	}
	if _, err := RegisterDBStats(nil, nil, "primary"); err == nil {
		t.Fatal("expected error for nil db with nil meter provider")
	}
}

func TestStartRuntimeMetricsAcceptsNilMeterProvider(t *testing.T) {
	if err := StartRuntimeMetrics(nil); err != nil {
		t.Fatalf("StartRuntimeMetrics(nil): %v", err)
	}
}

func TestRegisterDBStatsRecordsPoolMetrics(t *testing.T) {
	p, reader, _ := testProvider(t)

	stats := sql.DBStats{
		MaxOpenConnections: 25,
		OpenConnections:    10,
		InUse:              4,
		Idle:               6,
		WaitCount:          3,
		WaitDuration:       1500 * time.Millisecond,
		MaxIdleClosed:      2,
		MaxIdleTimeClosed:  1,
		MaxLifetimeClosed:  5,
	}

	unregister, err := registerDBStats(p.MeterProvider(), func() sql.DBStats { return stats }, "primary")
	if err != nil {
		t.Fatalf("registerDBStats: %v", err)
	}

	rm := collectMetrics(t, reader)

	got := map[string]map[string]float64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					if got[m.Name] == nil {
						got[m.Name] = map[string]float64{}
					}
					got[m.Name][formatAttrs(dp.Attributes)] = float64(dp.Value)
				}
			case metricdata.Sum[float64]:
				for _, dp := range data.DataPoints {
					if got[m.Name] == nil {
						got[m.Name] = map[string]float64{}
					}
					got[m.Name][formatAttrs(dp.Attributes)] = dp.Value
				}
			}
		}
	}

	assertMetric := func(name, attrs string, want float64) {
		t.Helper()
		v, ok := got[name][attrs]
		if !ok {
			t.Fatalf("metric %s{%s} missing; got %v", name, attrs, got[name])
		}
		if v != want {
			t.Errorf("metric %s{%s} = %v, want %v", name, attrs, v, want)
		}
	}

	assertMetric("db.client.connection.count", "db.client.connection.pool.name=primary,db.client.connection.state=used", 4)
	assertMetric("db.client.connection.count", "db.client.connection.pool.name=primary,db.client.connection.state=idle", 6)
	assertMetric("db.client.connection.max", "db.client.connection.pool.name=primary", 25)
	assertMetric("db.client.connection.wait_count", "db.client.connection.pool.name=primary", 3)
	assertMetric("db.client.connection.wait_duration", "db.client.connection.pool.name=primary", 1.5)
	assertMetric("db.client.connection.closed", "db.client.connection.pool.name=primary,reason=max_idle", 2)
	assertMetric("db.client.connection.closed", "db.client.connection.pool.name=primary,reason=max_idle_time", 1)
	assertMetric("db.client.connection.closed", "db.client.connection.pool.name=primary,reason=max_lifetime", 5)

	if err := unregister(); err != nil {
		t.Fatalf("unregister: %v", err)
	}
}

func TestRegisterDBStatsDefaultPoolName(t *testing.T) {
	p, reader, _ := testProvider(t)

	unregister, err := registerDBStats(p.MeterProvider(), func() sql.DBStats {
		return sql.DBStats{MaxOpenConnections: 10}
	}, "   ")
	if err != nil {
		t.Fatalf("registerDBStats: %v", err)
	}
	t.Cleanup(func() { _ = unregister() })

	rm := collectMetrics(t, reader)
	var foundDefault bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "db.client.connection.max" {
				continue
			}
			sum := m.Data.(metricdata.Sum[int64])
			for _, dp := range sum.DataPoints {
				if v, ok := dp.Attributes.Value(attribute.Key("db.client.connection.pool.name")); ok && v.AsString() == "default" {
					foundDefault = true
				}
			}
		}
	}
	if !foundDefault {
		t.Fatal("expected empty poolName to default to \"default\"")
	}
}

func collectMetrics(t *testing.T, reader interface {
	Collect(context.Context, *metricdata.ResourceMetrics) error
}) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return rm
}

func formatAttrs(set attribute.Set) string {
	var parts []string
	iter := set.Iter()
	for iter.Next() {
		kv := iter.Attribute()
		parts = append(parts, string(kv.Key)+"="+kv.Value.String())
	}
	return strings.Join(parts, ",")
}
