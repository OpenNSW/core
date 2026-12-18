// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/OpenNSW/core/remote/auth"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestManager_WithManagerTransportWrapper_TagsServiceAndPreservesTLS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	var (
		mu       sync.Mutex
		observed []string
	)
	mgr := NewManager(WithManagerTransportWrapper(func(serviceID string, base http.RoundTripper) http.RoundTripper {
		require.NotNil(t, base)
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			observed = append(observed, serviceID)
			mu.Unlock()
			return base.RoundTrip(req)
		})
	}))

	require.NoError(t, mgr.SetServices(ServiceConfig{
		ID:  "service-a",
		URL: srv.URL,
	}))

	var resp map[string]bool
	require.NoError(t, mgr.Call(context.Background(), "service-a", Request{Method: http.MethodGet, Path: "/ping"}, &resp))
	require.True(t, resp["ok"])

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"service-a"}, observed)
}

func TestNewClient_WithTransportWrapperAppliedAfterTLSOption(t *testing.T) {
	var baseWasTransport bool
	c := NewClient("https://example.invalid",
		WithTransportWrapper(func(base http.RoundTripper) http.RoundTripper {
			_, baseWasTransport = base.(*http.Transport)
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return base.RoundTrip(req)
			})
		}),
		WithClientCertificateFiles("/nonexistent/cert.pem", "/nonexistent/key.pem"),
	)

	require.True(t, baseWasTransport, "expected transport wrapper to wrap the mTLS *http.Transport regardless of option order")
	_, ok := c.httpClient.Transport.(roundTripFunc)
	require.True(t, ok, "expected wrapped RoundTripper to remain installed")
}

func TestManager_WithManagerAuthErrorObserver_FiresOnTokenFailure(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	t.Cleanup(tokenSrv.Close)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(apiSrv.Close)

	var (
		mu             sync.Mutex
		failedServices []string
		wrappedCalls   []string
	)
	mgr := NewManager(
		WithManagerAuthErrorObserver(func(serviceID string, err error) {
			require.Error(t, err)
			mu.Lock()
			failedServices = append(failedServices, serviceID)
			mu.Unlock()
		}),
		WithManagerTransportWrapper(func(serviceID string, base http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				wrappedCalls = append(wrappedCalls, serviceID)
				mu.Unlock()
				return base.RoundTrip(req)
			})
		}),
	)

	require.NoError(t, mgr.SetServices(ServiceConfig{
		ID:  "service-b",
		URL: apiSrv.URL,
		Auth: &auth.Config{
			Type: auth.TypeOAuth2,
			OAuth2: &auth.OAuth2Config{
				TokenURL:     tokenSrv.URL,
				ClientID:     "cid",
				ClientSecret: "csec",
			},
		},
	}))

	err := mgr.Call(context.Background(), "service-b", Request{Method: http.MethodGet, Path: "/check"}, nil)
	require.Error(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"service-b"}, failedServices)
	require.Equal(t, []string{"service-b"}, wrappedCalls)
}
