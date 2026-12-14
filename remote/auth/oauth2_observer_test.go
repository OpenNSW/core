// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOAuth2_TokenErrorObserverAndTransportWrapper(t *testing.T) {
	t.Run("invokes error observer on token fetch failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		var gotErr error
		var wrappedCalls int
		authenticator, err := Build(
			Config{
				Type: TypeOAuth2,
				OAuth2: &OAuth2Config{
					TokenURL:     srv.URL,
					ClientID:     "id",
					ClientSecret: "secret",
				},
			},
			WithTokenErrorObserver(func(e error) { gotErr = e }),
			WithTransportWrapper(func(base http.RoundTripper) http.RoundTripper {
				return testRoundTripper(func(r *http.Request) (*http.Response, error) {
					wrappedCalls++
					return base.RoundTrip(r)
				})
			}),
		)
		require.NoError(t, err)

		req, err := http.NewRequest(http.MethodGet, "https://api.example/resource", nil)
		require.NoError(t, err)
		require.Error(t, authenticator.Apply(req))
		require.Error(t, gotErr)
		require.Equal(t, 1, wrappedCalls)
	})

	t.Run("does not invoke error observer on success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-1","token_type":"Bearer","expires_in":3600}`))
		}))
		t.Cleanup(srv.Close)

		var called bool
		authenticator, err := Build(
			Config{
				Type: TypeOAuth2,
				OAuth2: &OAuth2Config{
					TokenURL:     srv.URL,
					ClientID:     "id",
					ClientSecret: "secret",
				},
			},
			WithTokenErrorObserver(func(error) { called = true }),
		)
		require.NoError(t, err)

		req, err := http.NewRequest(http.MethodGet, "https://api.example/resource", nil)
		require.NoError(t, err)
		require.NoError(t, authenticator.Apply(req))
		require.False(t, called)
	})
}
