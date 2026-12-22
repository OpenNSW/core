// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package signedurl

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The worked example from the action button design: a made-up dev key whose
// seed is the SHA-256 of "dev-action-key-2026-12", user u-8f3a, and a link
// that expires at 1797230000 (2026-12-14 06:33:20 UTC).
const (
	vectorKID     = "2026-12"
	vectorSubject = "u-8f3a"
	vectorPath    = "/api/v1/payments/checkouts/PAY-123/cancel"
	vectorExpires = 1797230000
	vectorTTL     = 5 * time.Minute
	vectorPublic  = "i1dtfSfxsUAF6ej0wwuneQCmrr01zgp9VoGSoJArnvo"
)

var vectorNow = time.Unix(vectorExpires, 0).Add(-vectorTTL)

func vectorKey() ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("dev-action-key-2026-12"))
	return ed25519.NewKeyFromSeed(seed[:])
}

// clock is a settable test clock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// newTestSigner returns a Signer for "action" over the vector key, on a clock
// the test can move.
func newTestSigner(t *testing.T) (*Signer, *clock) {
	t.Helper()
	keys, err := NewKeyset(vectorKID, map[string]ed25519.PrivateKey{vectorKID: vectorKey()})
	require.NoError(t, err)
	c := &clock{t: vectorNow}
	s, err := New("action", keys, c.now)
	require.NoError(t, err)
	return s, c
}

func vectorRequest() Request {
	return Request{Method: "POST", Path: vectorPath, Subject: vectorSubject}
}

func mustParse(t *testing.T, href string) *url.URL {
	t.Helper()
	u, err := url.Parse(href)
	require.NoError(t, err)
	return u
}

func TestVectors(t *testing.T) {
	assert.Equal(t, vectorPublic, base64.RawStdEncoding.EncodeToString(vectorKey().Public().(ed25519.PublicKey)))

	tests := []struct {
		name  string
		query url.Values
		want  string
	}{
		{
			name: "no params",
			want: vectorPath + "?exp=1797230000&kid=2026-12&sig=VK1EFhgFsPFl2Dwb3yYadcY4KoQnDsQv945iVzYUqDlriSyGRq0vNPA92mMCXn8vmwM1rLkZRFWS_MXE3NB6Cg",
		},
		{
			name:  "a signed query param",
			query: url.Values{"method": {"GOVPAY"}},
			want:  vectorPath + "?method=GOVPAY&exp=1797230000&kid=2026-12&sig=oJC7F7_cgqoxjCJNqIaWdKUj4bE0KW7hEpYksrOdZevMj4lBh12C543ouD6wHZquI_rJGsvJ6dRLZHTWEluSDg",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestSigner(t)
			req := vectorRequest()
			req.Query = tt.query
			href, err := s.Sign(req, vectorTTL)
			require.NoError(t, err)
			assert.Equal(t, tt.want, href)

			got, err := s.Verify("POST", mustParse(t, href), vectorSubject)
			require.NoError(t, err)
			if tt.query == nil {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, tt.query, got)
			}
		})
	}
}

func TestVerify_RejectsAlteredLinks(t *testing.T) {
	s, _ := newTestSigner(t)
	req := vectorRequest()
	req.Query = url.Values{"method": {"GOVPAY"}}
	href, err := s.Sign(req, vectorTTL)
	require.NoError(t, err)

	tests := []struct {
		name    string
		method  string
		href    string
		subject string
	}{
		{"another path", "POST", strings.Replace(href, "PAY-123", "PAY-999", 1), vectorSubject},
		{"another method", "DELETE", href, vectorSubject},
		{"another user", "POST", href, "u-1c77"},
		{"a later expiry", "POST", strings.Replace(href, "exp=1797230000", "exp=1797233600", 1), vectorSubject},
		{"the same expiry written differently", "POST", strings.Replace(href, "exp=1797230000", "exp=+1797230000", 1), vectorSubject},
		{"a changed param", "POST", strings.Replace(href, "method=GOVPAY", "method=CARD", 1), vectorSubject},
		{"a removed param", "POST", strings.Replace(href, "method=GOVPAY&", "", 1), vectorSubject},
		{"an added param", "POST", href + "&extra=1", vectorSubject},
		{"a repeated param", "POST", href + "&method=CARD", vectorSubject},
		{"a repeated exp", "POST", href + "&exp=1797233600", vectorSubject},
		{"no sig", "POST", href[:strings.Index(href, "&sig=")], vectorSubject},
		{"a malformed sig", "POST", href[:strings.Index(href, "&sig=")] + "&sig=not-a-signature", vectorSubject},
		{"an unknown kid", "POST", strings.Replace(href, "kid=2026-12", "kid=2027-01", 1), vectorSubject},
		{"a non-numeric exp", "POST", strings.Replace(href, "exp=1797230000", "exp=soon", 1), vectorSubject},
		{"a malformed query", "POST", href + ";x=1", vectorSubject},
		{"no subject", "POST", href, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.Verify(tt.method, mustParse(t, tt.href), tt.subject)
			assert.ErrorIs(t, err, ErrInvalid)
		})
	}

	t.Run("no URL", func(t *testing.T) {
		_, err := s.Verify("POST", nil, vectorSubject)
		assert.ErrorIs(t, err, ErrInvalid)
	})
}

func TestVerify_Expiry(t *testing.T) {
	s, c := newTestSigner(t)
	href, err := s.Sign(vectorRequest(), vectorTTL)
	require.NoError(t, err)
	u := mustParse(t, href)

	c.t = time.Unix(vectorExpires, 0).Add(-time.Second)
	_, err = s.Verify("POST", u, vectorSubject)
	require.NoError(t, err, "a link is accepted until its expiry")

	c.t = time.Unix(vectorExpires, 0)
	_, err = s.Verify("POST", u, vectorSubject)
	assert.ErrorIs(t, err, ErrExpired, "a link is refused from its expiry on")
	assert.NotErrorIs(t, err, ErrInvalid)

	// The signature is checked first, so a forged link is never reported as
	// merely expired.
	_, err = s.Verify("POST", u, "u-1c77")
	assert.ErrorIs(t, err, ErrInvalid)
	assert.NotErrorIs(t, err, ErrExpired)
}

func TestVerify_ParamOrderDoesNotMatter(t *testing.T) {
	s, _ := newTestSigner(t)
	req := vectorRequest()
	req.Query = url.Values{"b": {"2"}, "a": {"1"}}
	href, err := s.Sign(req, vectorTTL)
	require.NoError(t, err)

	u := mustParse(t, href)
	q := u.Query()
	u.RawQuery = "sig=" + q.Get("sig") + "&kid=" + q.Get("kid") + "&b=2&exp=" + q.Get("exp") + "&a=1"
	got, err := s.Verify("POST", u, vectorSubject)
	require.NoError(t, err)
	assert.Equal(t, req.Query, got)
}

func TestSignVerify_RoundTripsEscapedValues(t *testing.T) {
	s, _ := newTestSigner(t)
	ref := "PAY/12 3?#é"
	req := Request{
		Method:  "POST",
		Path:    "/api/v1/orders/" + url.PathEscape(ref) + "/validate",
		Query:   url.Values{"note": {"a&b=c d+é"}, "tags": {"x", "y"}},
		Subject: "user@example.org",
	}
	href, err := s.Sign(req, vectorTTL)
	require.NoError(t, err)

	u := mustParse(t, href)
	got, err := s.Verify("POST", u, req.Subject)
	require.NoError(t, err)
	assert.Equal(t, req.Query, got)
	assert.Equal(t, "/api/v1/orders/"+ref+"/validate", u.Path)
}

func TestKeyRotation(t *testing.T) {
	oldKey, newKey := vectorKey(), ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	c := &clock{t: vectorNow}
	signer := func(active string) *Signer {
		keys, err := NewKeyset(active, map[string]ed25519.PrivateKey{"old": oldKey, "new": newKey})
		require.NoError(t, err)
		s, err := New("action", keys, c.now)
		require.NoError(t, err)
		return s
	}

	before := signer("old")
	href, err := before.Sign(vectorRequest(), vectorTTL)
	require.NoError(t, err)
	assert.Contains(t, href, "kid=old")

	after := signer("new")
	_, err = after.Verify("POST", mustParse(t, href), vectorSubject)
	require.NoError(t, err, "a link signed before the rotation still verifies")

	href, err = after.Sign(vectorRequest(), vectorTTL)
	require.NoError(t, err)
	assert.Contains(t, href, "kid=new")
	_, err = before.Verify("POST", mustParse(t, href), vectorSubject)
	require.NoError(t, err, "a server that holds the new key but has not activated it verifies its links")
}

func TestPurposeSeparatesLinks(t *testing.T) {
	keys, err := NewKeyset(vectorKID, map[string]ed25519.PrivateKey{vectorKID: vectorKey()})
	require.NoError(t, err)
	action, err := New("action", keys, func() time.Time { return vectorNow })
	require.NoError(t, err)
	other, err := New("download", keys, func() time.Time { return vectorNow })
	require.NoError(t, err)

	href, err := action.Sign(vectorRequest(), vectorTTL)
	require.NoError(t, err)
	_, err = other.Verify("POST", mustParse(t, href), vectorSubject)
	assert.ErrorIs(t, err, ErrInvalid)
}

func TestSign_RefusesBadRequests(t *testing.T) {
	s, _ := newTestSigner(t)
	tests := []struct {
		name   string
		mutate func(*Request)
	}{
		{"an empty method", func(r *Request) { r.Method = "" }},
		{"a lower-case method", func(r *Request) { r.Method = "post" }},
		{"a relative path", func(r *Request) { r.Path = "api/v1/x" }},
		{"a scheme-relative path", func(r *Request) { r.Path = "//evil.example/x" }},
		{"a full URL", func(r *Request) { r.Path = "https://evil.example/x" }},
		{"a path with a query", func(r *Request) { r.Path = "/api/v1/x?y=1" }},
		{"a path with an empty query", func(r *Request) { r.Path = "/api/v1/x?" }},
		{"a path with a fragment", func(r *Request) { r.Path = "/api/v1/x#y" }},
		{"an unescaped path", func(r *Request) { r.Path = "/api/v1/a b" }},
		{"an unfilled placeholder", func(r *Request) { r.Path = "/api/v1/orders/{ref}/validate" }},
		{"a half-filled placeholder", func(r *Request) { r.Path = "/api/v1/orders/}ref{/validate" }},
		{"a dot-dot segment", func(r *Request) { r.Path = "/api/v1/orders/../admin" }},
		{"an escaped dot-dot segment", func(r *Request) { r.Path = "/api/v1/orders/%2e%2E/admin" }},
		{"a dot segment", func(r *Request) { r.Path = "/api/v1/orders/./x" }},
		{"no subject", func(r *Request) { r.Subject = "" }},
		{"a subject with a NUL byte", func(r *Request) { r.Subject = "u\x00x" }},
		{"a reserved exp param", func(r *Request) { r.Query = url.Values{ParamExpires: {"1"}} }},
		{"a reserved kid param", func(r *Request) { r.Query = url.Values{ParamKeyID: {"k"}} }},
		{"a reserved sig param", func(r *Request) { r.Query = url.Values{ParamSignature: {"s"}} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := vectorRequest()
			tt.mutate(&req)
			_, err := s.Sign(req, vectorTTL)
			assert.Error(t, err)
		})
	}

	t.Run("a ttl under one second", func(t *testing.T) {
		// exp has one-second precision: 500ms would be stored as an expiry
		// that has already passed.
		for _, ttl := range []time.Duration{0, -time.Minute, 500 * time.Millisecond, time.Second - 1} {
			_, err := s.Sign(vectorRequest(), ttl)
			assert.Error(t, err)
		}
	})
}

func TestParseSeed(t *testing.T) {
	seed := sha256.Sum256([]byte("dev-action-key-2026-12"))
	key, err := ParseSeed(" " + base64.StdEncoding.EncodeToString(seed[:]) + "\n")
	require.NoError(t, err)
	assert.Equal(t, vectorKey(), key)

	_, err = ParseSeed("not base64!")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not base64!", "the error never repeats the value")

	_, err = ParseSeed(base64.StdEncoding.EncodeToString([]byte("short")))
	assert.Error(t, err)
}

func TestNewKeyset(t *testing.T) {
	key := vectorKey()
	tests := []struct {
		name   string
		active string
		keys   map[string]ed25519.PrivateKey
	}{
		{"no keys", "a", nil},
		{"an active key ID not in the set", "b", map[string]ed25519.PrivateKey{"a": key}},
		{"a key ID with upper case", "A", map[string]ed25519.PrivateKey{"A": key}},
		{"a key ID unsafe in a URL", "a&b", map[string]ed25519.PrivateKey{"a&b": key}},
		{"a key ID too long", strings.Repeat("a", 33), map[string]ed25519.PrivateKey{strings.Repeat("a", 33): key}},
		{"a short key", "a", map[string]ed25519.PrivateKey{"a": key[:10]}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewKeyset(tt.active, tt.keys)
			assert.Error(t, err)
		})
	}

	t.Run("the active key is copied", func(t *testing.T) {
		mutable := append(ed25519.PrivateKey(nil), key...)
		keys, err := NewKeyset("a", map[string]ed25519.PrivateKey{"a": mutable})
		require.NoError(t, err)
		clear(mutable)
		s, err := New("action", keys, func() time.Time { return vectorNow })
		require.NoError(t, err)
		href, err := s.Sign(vectorRequest(), vectorTTL)
		require.NoError(t, err)
		assert.Contains(t, href, "sig=VK1EFhgF", "still signs with the key as it was given")
	})
}

func TestNew(t *testing.T) {
	keys, err := NewKeyset(vectorKID, map[string]ed25519.PrivateKey{vectorKID: vectorKey()})
	require.NoError(t, err)

	_, err = New("", keys, nil)
	require.Error(t, err)
	_, err = New("a\x00b", keys, nil)
	require.Error(t, err)
	_, err = New("action", nil, nil)
	require.Error(t, err)
	_, err = New("action", &Keyset{}, nil)
	require.Error(t, err, "a Keyset not made by NewKeyset has no private key")

	s, err := New("action", keys, nil)
	require.NoError(t, err)
	href, err := s.Sign(vectorRequest(), vectorTTL)
	require.NoError(t, err)
	_, err = s.Verify("POST", mustParse(t, href), vectorSubject)
	require.NoError(t, err, "a nil clock means time.Now")

	// The shortest ttl Sign accepts must still verify when checked right away,
	// even when the clock sits just before a whole second.
	late := time.Unix(vectorExpires, 999_000_000)
	s, err = New("action", keys, func() time.Time { return late })
	require.NoError(t, err)
	href, err = s.Sign(vectorRequest(), time.Second)
	require.NoError(t, err)
	_, err = s.Verify("POST", mustParse(t, href), vectorSubject)
	require.NoError(t, err, "a one-second link is valid when issued")
}

func TestErrorsAreDistinct(t *testing.T) {
	assert.False(t, errors.Is(ErrInvalid, ErrExpired))
	assert.False(t, errors.Is(ErrExpired, ErrInvalid))
}
