// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/OpenNSW/core/remote/internal/obs"
)

// reservedEndpointParams are set by the client-credentials flow itself. Letting
// configuration override them would either break the grant or, for the credential pair,
// transmit it by two routes at once — this authenticator always uses client_secret_basic.
var reservedEndpointParams = []string{"grant_type", "scope", "client_id", "client_secret"}

// EndpointParams carries extra parameters for the token request. They are sent in the
// request body alongside grant_type and scope, as RFC 6749 §3.2 requires — for example the
// RFC 8707 `resource` indicator, which names the resource server an access token is for.
//
// It is url.Values so it drops straight into the token request (and into
// golang.org/x/oauth2/clientcredentials.Config.EndpointParams) without conversion, but its
// JSON and YAML accept either a string or an array of strings per key, since a single value
// is the normal case:
//
//	"endpointParams": { "resource": "https://api.example" }
//	"endpointParams": { "resource": ["https://a.example", "https://b.example"] }
type EndpointParams url.Values

// UnmarshalJSON accepts a string or an array of strings for each key.
func (p *EndpointParams) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("endpointParams: %w", err)
	}

	out := make(EndpointParams, len(raw))
	for key, value := range raw {
		values, err := decodeEndpointParamValue(value)
		if err != nil {
			return fmt.Errorf("endpointParams: %q %w", key, err)
		}
		out[key] = values
	}

	*p = out
	return nil
}

// errNotStringOrArray describes the only shapes an endpoint parameter value may take. It is
// wrapped with the offending key, so it reads as `"resource" must be a string or …`.
var errNotStringOrArray = fmt.Errorf("must be a string or an array of strings")

// decodeEndpointParamValue reads one endpoint parameter value: a string, or an array of
// strings.
//
// JSON null is rejected at both levels. encoding/json accepts it into a string and into an
// array element, leaving the zero value behind, so `"resource": null` would otherwise decode
// to a single empty string and be sent as a bare `resource=` — a parameter the caller never
// asked for, in the position where an authorization server is most likely to reject the whole
// request without saying which value was wrong.
func decodeEndpointParamValue(value json.RawMessage) ([]string, error) {
	if isJSONNull(value) {
		return nil, fmt.Errorf("%w, not null", errNotStringOrArray)
	}

	var single string
	if err := json.Unmarshal(value, &single); err == nil {
		return []string{single}, nil
	}

	// Decoded element by element rather than straight into []string, so a null element can
	// be told apart from an empty string.
	var elements []json.RawMessage
	if err := json.Unmarshal(value, &elements); err != nil {
		return nil, errNotStringOrArray
	}

	multiple := make([]string, 0, len(elements))
	for _, element := range elements {
		var s string
		if isJSONNull(element) {
			return nil, fmt.Errorf("%w, not null", errNotStringOrArray)
		}
		if err := json.Unmarshal(element, &s); err != nil {
			return nil, errNotStringOrArray
		}
		multiple = append(multiple, s)
	}
	return multiple, nil
}

// UnmarshalYAML accepts the same shapes as UnmarshalJSON: a string or a sequence of
// strings for each key, with null rejected at both levels. It uses the callback form
// of the YAML unmarshaler interface, which the common YAML decoders all honour, so
// this package depends on no YAML library.
func (p *EndpointParams) UnmarshalYAML(unmarshal func(any) error) error {
	var raw map[string]any
	if err := unmarshal(&raw); err != nil {
		return fmt.Errorf("endpointParams: %w", err)
	}

	out := make(EndpointParams, len(raw))
	for key, value := range raw {
		values, err := endpointParamValues(value)
		if err != nil {
			return fmt.Errorf("endpointParams: %q %w", key, err)
		}
		out[key] = values
	}

	*p = out
	return nil
}

// endpointParamValues reads one decoded YAML endpoint parameter value: a string, or a
// sequence of strings. Other scalars (numbers, booleans) are rejected rather than
// stringified, matching the JSON form.
func endpointParamValues(value any) ([]string, error) {
	switch v := value.(type) {
	case nil:
		return nil, fmt.Errorf("%w, not null", errNotStringOrArray)
	case string:
		return []string{v}, nil
	case []any:
		multiple := make([]string, 0, len(v))
		for _, element := range v {
			switch s := element.(type) {
			case nil:
				return nil, fmt.Errorf("%w, not null", errNotStringOrArray)
			case string:
				multiple = append(multiple, s)
			default:
				return nil, errNotStringOrArray
			}
		}
		return multiple, nil
	default:
		return nil, errNotStringOrArray
	}
}

// isJSONNull reports whether raw is the JSON null literal.
func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// validate rejects parameters the flow sets itself.
func (p EndpointParams) validate() error {
	for _, key := range reservedEndpointParams {
		if _, ok := p[key]; ok {
			return fmt.Errorf("endpointParams must not set %q: it is set by the client-credentials flow", key)
		}
	}
	return nil
}

type OAuth2Config struct {
	TokenURL              string         `json:"tokenURL" yaml:"tokenURL"`
	ClientID              string         `json:"clientID" yaml:"clientID"`
	ClientSecret          string         `json:"clientSecret" yaml:"clientSecret"`
	Scopes                []string       `json:"scopes,omitempty" yaml:"scopes,omitempty"`
	InsecureSkipTLSVerify bool           `json:"insecureSkipTLSVerify,omitempty" yaml:"insecureSkipTLSVerify,omitempty"`
	EndpointParams        EndpointParams `json:"endpointParams,omitempty" yaml:"endpointParams,omitempty"`
}

// build validates the settings and constructs the authenticator.
func (c OAuth2Config) build(opts buildOptions) (Authenticator, error) {
	// Validated here, not just at token-request time, so a bad configuration fails when
	// services are loaded rather than on the first outbound call.
	if err := c.EndpointParams.validate(); err != nil {
		return nil, fmt.Errorf("oauth2: %w", err)
	}
	auth := NewOAuth2(c.TokenURL, c.ClientID, c.ClientSecret, c.Scopes,
		WithEndpointParams(url.Values(c.EndpointParams)),
		WithOAuth2Logger(opts.logger),
		WithOAuth2TokenErrorObserver(opts.onTokenError),
		WithOAuth2TransportWrapper(opts.transportWrapper))
	auth.SetInsecureSkipTLSVerify(c.InsecureSkipTLSVerify)
	return auth, nil
}

type OAuth2 struct {
	tokenURL              string
	clientID              string
	clientSecret          string
	scopes                []string
	endpointParams        url.Values
	insecureSkipTLSVerify bool
	logger                *slog.Logger
	onTokenError          func(error)
	transportWrapper      func(http.RoundTripper) http.RoundTripper

	// Internal client for fetching tokens
	httpClient *http.Client

	mu          sync.Mutex
	accessToken string
	expiry      time.Time
}

// OAuth2Option configures an OAuth2 authenticator.
type OAuth2Option func(*OAuth2)

// WithEndpointParams adds extra parameters to the token request body. Empty values are
// ignored. See EndpointParams for what belongs here.
func WithEndpointParams(params url.Values) OAuth2Option {
	return func(a *OAuth2) {
		if len(params) > 0 {
			a.endpointParams = params
		}
	}
}

// WithOAuth2Logger sets the logger token fetches are reported to. A nil logger
// leaves the default, slog.Default().
func WithOAuth2Logger(logger *slog.Logger) OAuth2Option {
	return func(a *OAuth2) {
		if logger != nil {
			a.logger = logger
		}
	}
}

// WithOAuth2TokenErrorObserver registers a callback invoked whenever a token
// refresh fails. A nil function is ignored.
func WithOAuth2TokenErrorObserver(fn func(error)) OAuth2Option {
	return func(a *OAuth2) {
		if fn != nil {
			a.onTokenError = fn
		}
	}
}

// WithOAuth2TransportWrapper wraps the http.RoundTripper used for token
// requests. A nil wrapper is ignored.
func WithOAuth2TransportWrapper(wrap func(http.RoundTripper) http.RoundTripper) OAuth2Option {
	return func(a *OAuth2) {
		if wrap != nil {
			a.transportWrapper = wrap
		}
	}
}

// NewOAuth2 builds an OAuth2 client-credentials authenticator from
// already-resolved values.
func NewOAuth2(tokenURL, clientID, clientSecret string, scopes []string, opts ...OAuth2Option) *OAuth2 {
	a := &OAuth2{
		tokenURL:     tokenURL,
		clientID:     clientID,
		clientSecret: clientSecret,
		scopes:       scopes,
		logger:       slog.Default(),
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// SetInsecureSkipTLSVerify controls whether the OAuth2 token request client skips
// certificate verification. This is intended for local development with self-signed
// identity-provider certificates only.
func (a *OAuth2) SetInsecureSkipTLSVerify(skip bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.insecureSkipTLSVerify = skip
	if a.httpClient == nil {
		return
	}
	if skip {
		a.httpClient.Transport = a.wrapTransport(&http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		})
		return
	}
	a.httpClient.Transport = a.wrapTransport(nil)
}

func (a *OAuth2) wrapTransport(base http.RoundTripper) http.RoundTripper {
	if a.transportWrapper == nil {
		return base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	if wrapped := a.transportWrapper(base); wrapped != nil {
		return wrapped
	}
	return base
}

type oauth2TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

// oauth2ErrorResponse is the error payload of RFC 6749 §5.2.
type oauth2ErrorResponse struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// maxErrorBodyBytes caps how much of a failed token response is read for diagnostics.
const maxErrorBodyBytes = 4 << 10

// oauthErrorDetail extracts the RFC 6749 §5.2 error code and description from a failed
// token response, formatted for appending to an error message. Without it a rejection
// reads only as a status code, which hides the reason — `invalid_target` for a resource
// indicator that names no registered resource server, say, or `invalid_scope`.
//
// Returns an empty string when the body is missing, unreadable, or not an OAuth2 error;
// the caller still reports the status code, so nothing is lost.
func oauthErrorDetail(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes))
	if err != nil || len(raw) == 0 {
		return ""
	}

	var errResp oauth2ErrorResponse
	if err := json.Unmarshal(raw, &errResp); err != nil || errResp.Error == "" {
		return ""
	}

	if errResp.Description == "" {
		return ": " + errResp.Error
	}
	return ": " + errResp.Error + ": " + errResp.Description
}

func (a *OAuth2) Apply(req *http.Request) error {
	token, err := a.getToken(req.Context())
	if err != nil {
		return fmt.Errorf("remote/auth: oauth2 failed: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// getToken retrieves a valid token from cache or fetches a new one if expired.
func (a *OAuth2) getToken(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	// Return cached token if still valid (with 1-minute buffer for safety)
	if a.accessToken != "" && time.Now().Add(time.Minute).Before(a.expiry) {
		return a.accessToken, nil
	}

	// Fetch new token
	token, expiry, err := a.refreshToken(ctx)
	if err != nil {
		// Logged here as well as returned: the error surfaces on whichever request
		// happened to trigger the fetch, but the failure affects every call to the
		// service until a fetch succeeds.
		a.logger.With(a.tokenServerAttrs()...).WarnContext(ctx, "remote/auth: oauth2 token fetch failed",
			"error", err,
		)
		if a.onTokenError != nil {
			a.onTokenError(err)
		}
		return "", err
	}

	a.accessToken = token
	a.expiry = expiry
	a.logger.With(a.tokenServerAttrs()...).DebugContext(ctx, "remote/auth: oauth2 token fetched",
		"expires_in", time.Until(expiry).Round(time.Second),
	)

	return a.accessToken, nil
}

// tokenServerAttrs are the token endpoint's server.address and server.port, for
// logging, or none if the token URL does not parse. The full URL is never logged,
// since its query string may carry credentials.
func (a *OAuth2) tokenServerAttrs() []any {
	u, err := url.Parse(a.tokenURL)
	if err != nil {
		return nil
	}
	return obs.ServerAttrs(u)
}

func (a *OAuth2) refreshToken(ctx context.Context) (string, time.Time, error) {
	if a.httpClient == nil {
		a.httpClient = &http.Client{Timeout: 10 * time.Second}
		if a.insecureSkipTLSVerify {
			a.httpClient.Transport = a.wrapTransport(&http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			})
		} else {
			a.httpClient.Transport = a.wrapTransport(nil)
		}
	} else if a.insecureSkipTLSVerify && a.httpClient.Transport == nil {
		a.httpClient.Transport = a.wrapTransport(&http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		})
	}

	data := url.Values{}
	data.Set("grant_type", "client_credentials")
	if len(a.scopes) > 0 {
		data.Set("scope", strings.Join(a.scopes, " "))
	}
	// Re-checked here because an authenticator can also be built programmatically, which
	// does not go through OAuth2Config.build.
	if err := EndpointParams(a.endpointParams).validate(); err != nil {
		return "", time.Time{}, err
	}
	for key, values := range a.endpointParams {
		data[key] = values
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		// A malformed token URL fails here with a *url.Error whose message is the
		// full URL, query string included, so it is redacted like a transport error.
		return "", time.Time{}, fmt.Errorf("failed to create token request: %w", obs.RedactURL(err))
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Authenticate with client_secret_basic (RFC 6749 §2.3.1): credentials go in
	// the Authorization header, form-url-encoded then base64. This is the OAuth2
	// recommended method and is required by some providers; credentials in the
	// body (client_secret_post) are not universally accepted.
	req.SetBasicAuth(url.QueryEscape(a.clientID), url.QueryEscape(a.clientSecret))

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("token request failed: %w", obs.RedactURL(err))
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			a.logger.WarnContext(ctx, "remote/auth: failed to close token response body", "error", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("token request returned status %d%s",
			resp.StatusCode, oauthErrorDetail(resp.Body))
	}

	var tokenResp oauth2TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to decode token response: %w", err)
	}

	if tokenResp.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("token response contained no access token")
	}

	// Calculate absolute expiry time
	expiry := time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)

	return tokenResp.AccessToken, expiry, nil
}
