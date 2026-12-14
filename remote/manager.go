// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package remote

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OpenNSW/core/remote/auth"
	"github.com/OpenNSW/core/remote/internal/obs"
)

// TLSSettings configures transport-level client authentication (mTLS) for a
// service. Both values are filesystem paths to PEM files, read on each TLS
// handshake (see WithClientCertificateFiles) so rotated material is picked up
// without a restart.
type TLSSettings struct {
	ClientCertFile string `json:"clientCertFile" yaml:"clientCertFile"`
	ClientKeyFile  string `json:"clientKeyFile" yaml:"clientKeyFile"`
}

// ServiceConfig declares one remote service. It is plain data with json and yaml
// tags: the application decodes it from wherever it keeps its configuration and
// hands the result to Manager.SetServices.
type ServiceConfig struct {
	ID      string       `json:"id" yaml:"id"`
	URL     string       `json:"url" yaml:"url"`
	Timeout string       `json:"timeout" yaml:"timeout"`
	Auth    *auth.Config `json:"auth,omitempty" yaml:"auth,omitempty"`
	TLS     *TLSSettings `json:"tls,omitempty" yaml:"tls,omitempty"`
}

type Manager struct {
	mu             sync.RWMutex
	configs        map[string]ServiceConfig
	clients        map[string]*Client
	authenticators map[string]auth.Authenticator

	// logger, transportWrapper, and onAuthError are set once by NewManager and
	// never changed, so they are read without mu.
	logger           *slog.Logger
	transportWrapper ManagerTransportWrapper
	onAuthError      func(serviceID string, err error)
}

// ManagerTransportWrapper wraps the underlying http.RoundTripper for the
// named service (for example to attach tracing or metrics tagged with
// serviceID). base is never nil.
type ManagerTransportWrapper func(serviceID string, base http.RoundTripper) http.RoundTripper

// ManagerOption configures a Manager.
type ManagerOption func(*Manager)

// WithManagerLogger sets the logger the manager, its clients and their
// authenticators write to. Each client and authenticator logs with a
// remote.service attribute naming its service. Without it, or with a nil
// logger, slog.Default() is used, as it stands when NewManager is called.
func WithManagerLogger(logger *slog.Logger) ManagerOption {
	return func(m *Manager) {
		if logger != nil {
			m.logger = logger
		}
	}
}

// WithManagerTransportWrapper wraps the underlying HTTP transport of every
// service client (and OAuth2 token client) built by the manager, passing the
// service's logical ID. Per-service TLS settings and timeouts are preserved.
func WithManagerTransportWrapper(wrap ManagerTransportWrapper) ManagerOption {
	return func(m *Manager) {
		if wrap != nil {
			m.transportWrapper = wrap
		}
	}
}

// WithManagerAuthErrorObserver registers a callback invoked whenever an
// authenticator (such as OAuth2) fails to fetch a token for a service.
func WithManagerAuthErrorObserver(fn func(serviceID string, err error)) ManagerOption {
	return func(m *Manager) {
		if fn != nil {
			m.onAuthError = fn
		}
	}
}

func NewManager(opts ...ManagerOption) *Manager {
	m := &Manager{
		configs:        make(map[string]ServiceConfig),
		clients:        make(map[string]*Client),
		authenticators: make(map[string]auth.Authenticator),
		logger:         slog.Default(),
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// SetServices validates services and replaces the manager's registry with them.
// It is all-or-nothing: on error the existing registry is left untouched. Cached
// clients are discarded, so subsequent calls use the new configuration.
func (m *Manager) SetServices(services ...ServiceConfig) error {
	// Prepare the new state before taking the lock, so a failure leaves the
	// manager's existing state untouched rather than corrupted.
	configs := make(map[string]ServiceConfig, len(services))
	authenticators := make(map[string]auth.Authenticator)
	for _, cfg := range services {
		// Normalize URL by removing trailing slash for consistent matching
		cfg.URL = strings.TrimSuffix(cfg.URL, "/")
		configs[cfg.ID] = cfg

		// Build authenticators eagerly so any misconfiguration (unsupported
		// type, missing settings, reserved endpoint params) fails loud at
		// startup rather than on the first request.
		if cfg.Auth != nil {
			serviceID := cfg.ID
			authOpts := []auth.BuildOption{
				auth.WithLogger(m.logger.With(obs.AttrService, serviceID)),
			}
			if m.onAuthError != nil {
				authOpts = append(authOpts, auth.WithTokenErrorObserver(func(err error) {
					m.onAuthError(serviceID, err)
				}))
			}
			if m.transportWrapper != nil {
				authOpts = append(authOpts, auth.WithTransportWrapper(func(base http.RoundTripper) http.RoundTripper {
					return m.transportWrapper(serviceID, base)
				}))
			}
			authenticator, err := auth.Build(*cfg.Auth, authOpts...)
			if err != nil {
				return fmt.Errorf("remote: failed to configure auth for service %q: %w", cfg.ID, err)
			}
			authenticators[cfg.ID] = authenticator
		}

		// Validate the tls config shape now, but defer reading the PEM files to
		// the first client build (GetClient): mTLS material is operator-supplied
		// and often absent in dev setups, and deferring lets it be provided
		// after boot without failing startup for every other service.
		if cfg.TLS != nil && (cfg.TLS.ClientCertFile == "" || cfg.TLS.ClientKeyFile == "") {
			return fmt.Errorf("remote: service %q tls config requires both clientCertFile and clientKeyFile", cfg.ID)
		}
	}

	// Swap in the validated state atomically, and reset the client cache.
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clients = make(map[string]*Client)
	m.configs = configs
	m.authenticators = authenticators

	m.logger.Info("remote: services loaded", "count", len(configs))
	return nil
}

func (m *Manager) Call(ctx context.Context, serviceID string, req Request, response interface{}) error {
	client, err := m.GetClient(serviceID)
	if err != nil {
		return err
	}

	return client.Request(ctx, req, response)
}

// CallRaw sends a raw-bodied request (e.g. a SOAP/XML envelope, via
// req.Body = RawBody{...}) to a registered service. See Client.RawRequest for
// the error semantics: a non-2xx status is returned in the response, not as
// an error.
func (m *Manager) CallRaw(ctx context.Context, serviceID string, req Request) (*RawResponse, error) {
	client, err := m.GetClient(serviceID)
	if err != nil {
		return nil, err
	}
	return client.RawRequest(ctx, req)
}

func (m *Manager) GetClient(id string) (*Client, error) {
	m.mu.RLock()
	client, ok := m.clients[id]
	m.mu.RUnlock()

	if ok {
		return client, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if client, ok := m.clients[id]; ok {
		return client, nil
	}

	cfg, ok := m.configs[id]
	if !ok {
		return nil, fmt.Errorf("remote: service %q not found in registry", id)
	}

	opts := []Option{WithLogger(m.logger.With(obs.AttrService, id))}

	if cfg.Timeout != "" {
		d, err := time.ParseDuration(cfg.Timeout)
		if err != nil {
			return nil, fmt.Errorf("remote: invalid timeout %q for service %q: %w", cfg.Timeout, id, err)
		}
		opts = append(opts, WithTimeout(d))
	}

	// Authenticators are built once, when services are set (see SetServices).
	if authenticator, ok := m.authenticators[id]; ok {
		opts = append(opts, WithAuthenticator(authenticator))
	}

	// The client certificate is read from disk on each TLS handshake (see
	// WithClientCertificateFiles): a missing PEM fails the call, not startup,
	// and rotated material is picked up by new connections without a restart.
	if cfg.TLS != nil {
		opts = append(opts, WithClientCertificateFiles(cfg.TLS.ClientCertFile, cfg.TLS.ClientKeyFile))
	}

	if m.transportWrapper != nil {
		serviceID := id
		opts = append(opts, WithTransportWrapper(func(base http.RoundTripper) http.RoundTripper {
			return m.transportWrapper(serviceID, base)
		}))
	}

	newClient := NewClient(cfg.URL, opts...)
	m.clients[id] = newClient

	return newClient, nil
}

func (m *Manager) ListServices() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	ids := make([]string, 0, len(m.configs))
	for id := range m.configs {
		ids = append(ids, id)
	}
	return ids
}
