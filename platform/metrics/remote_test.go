// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenNSW/core/remote"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestNewRemoteTransportWrapper_RecordsRequestsWithoutURLLeaks(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	var baseWrapCalled bool
	wrapper, err := NewRemoteTransportWrapper(mp, func(base http.RoundTripper) http.RoundTripper {
		baseWrapCalled = true
		return base
	})
	require.NoError(t, err)

	mgr := remote.NewManager(remote.WithManagerTransportWrapper(wrapper))
	require.NoError(t, mgr.SetServices(remote.ServiceConfig{
		ID:  "service-a",
		URL: srv.URL,
	}))

	_, err = mgr.CallRaw(context.Background(), "service-a", remote.Request{
		Method: http.MethodGet,
		Path:   "/permits/secret-id-999?token=do-not-leak",
	})
	require.NoError(t, err)
	require.True(t, baseWrapCalled)

	_, err = mgr.CallRaw(context.Background(), "service-a", remote.Request{
		Method: http.MethodPost,
		Path:   "/fail",
	})
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	metricsByName := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			metricsByName[m.Name] = m
		}
	}

	require.Contains(t, metricsByName, "nsw.remote.requests")
	require.Contains(t, metricsByName, "nsw.remote.request.duration")

	sum := metricsByName["nsw.remote.requests"].Data.(metricdata.Sum[int64])
	require.Len(t, sum.DataPoints, 2)

	var sawOK, sawServerErr bool
	for _, dp := range sum.DataPoints {
		// Ensure raw path/query never leaks onto any attribute.
		iter := dp.Attributes.Iter()
		for iter.Next() {
			val := iter.Attribute().Value.String()
			require.NotContains(t, val, "secret-id-999")
			require.NotContains(t, val, "do-not-leak")
		}

		svc := remoteAttrString(dp.Attributes, "remote.service")
		outcome := remoteAttrString(dp.Attributes, "outcome")
		code, hasCode := dp.Attributes.Value(attribute.Key("http.response.status_code"))
		require.Equal(t, "service-a", svc)
		require.True(t, hasCode)
		if outcome == "ok" && code.AsInt64() == http.StatusOK {
			sawOK = true
			require.Equal(t, int64(1), dp.Value)
		}
		if outcome == "server_error" && code.AsInt64() == http.StatusBadGateway {
			sawServerErr = true
			require.Equal(t, int64(1), dp.Value)
		}
	}
	require.True(t, sawOK)
	require.True(t, sawServerErr)
}

func TestNewRemoteTransportWrapper_RecordsTransportError(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	wrapper, err := NewRemoteTransportWrapper(mp, nil)
	require.NoError(t, err)

	rt := wrapper("service-b", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	}))

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://service-b.example/check", nil)
	require.NoError(t, err)
	resp, err := rt.RoundTrip(req)
	require.Nil(t, resp)
	require.Error(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	var sawTransportErr bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "nsw.remote.requests" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if remoteAttrString(dp.Attributes, "remote.service") == "service-b" &&
					remoteAttrString(dp.Attributes, "outcome") == "transport_error" {
					sawTransportErr = true
					require.Equal(t, int64(1), dp.Value)
				}
			}
		}
	}
	require.True(t, sawTransportErr)
}

func TestNewRemoteTransportWrapper_NormalizesEmptyMethodAndNilResponse(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	wrapper, err := NewRemoteTransportWrapper(mp, nil)
	require.NoError(t, err)

	rt := wrapper("service-c", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, nil
	}))

	req, err := http.NewRequestWithContext(context.Background(), "", "https://service-c.example/ping", nil)
	require.NoError(t, err)
	req.Method = ""

	resp, err := rt.RoundTrip(req)
	require.Nil(t, resp)
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	var found bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "nsw.remote.requests" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if remoteAttrString(dp.Attributes, "remote.service") == "service-c" &&
					remoteAttrString(dp.Attributes, "http.request.method") == http.MethodGet &&
					remoteAttrString(dp.Attributes, "outcome") == "transport_error" {
					found = true
					require.Equal(t, int64(1), dp.Value)
				}
			}
		}
	}
	require.True(t, found)
}

func TestNewRemoteAuthErrorObserver_RecordsServiceErrorsAndNilProvider(t *testing.T) {
	noopObs, err := NewRemoteAuthErrorObserver(nil)
	require.NoError(t, err)
	require.NotPanics(t, func() { noopObs("svc", errors.New("boom")) })

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	obs, err := NewRemoteAuthErrorObserver(mp)
	require.NoError(t, err)
	obs("partner-api", errors.New("invalid_client: secret-xyz"))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	var found bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "nsw.remote.auth.errors" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				iter := dp.Attributes.Iter()
				for iter.Next() {
					require.NotContains(t, iter.Attribute().Value.String(), "secret-xyz")
				}
				if remoteAttrString(dp.Attributes, "remote.service") == "partner-api" {
					found = true
					require.Equal(t, int64(1), dp.Value)
				}
			}
		}
	}
	require.True(t, found)
}

func remoteAttrString(set attribute.Set, key string) string {
	v, ok := set.Value(attribute.Key(key))
	if !ok {
		return ""
	}
	return v.AsString()
}
