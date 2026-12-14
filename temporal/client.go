// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package temporal

import (
	"log/slog"
	"net"
	"strconv"

	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"
)

// ClientOption configures optional settings on NewClient.
type ClientOption func(*client.Options)

// WithMetricsHandler sets the Temporal SDK MetricsHandler used by the client
// and any workers sharing it. Passing nil leaves the handler unset.
func WithMetricsHandler(handler client.MetricsHandler) ClientOption {
	return func(o *client.Options) {
		if handler != nil {
			o.MetricsHandler = handler
		}
	}
}

// NewClient creates a shared Temporal client for all workflow runtimes.
func NewClient(cfg Config, opts ...ClientOption) (client.Client, error) {
	clientOpts, err := optionsFromConfig(cfg, opts...)
	if err != nil {
		return nil, err
	}
	c, err := client.Dial(clientOpts)
	if err != nil {
		return nil, err
	}
	slog.Info("temporal client connected", "host", cfg.Host, "namespace", cfg.Namespace, "tls", cfg.TLS != nil)
	return c, nil
}

func optionsFromConfig(cfg Config, extra ...ClientOption) (client.Options, error) {
	opts := client.Options{
		HostPort:  net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Namespace: cfg.Namespace,
		Logger:    temporallog.NewStructuredLogger(slog.Default()),
	}
	if cfg.TLS != nil {
		tlsConfig, err := clientTLSConfig(*cfg.TLS)
		if err != nil {
			return client.Options{}, err
		}
		opts.ConnectionOptions.TLS = tlsConfig
	}
	for _, opt := range extra {
		if opt != nil {
			opt(&opts)
		}
	}
	return opts, nil
}
