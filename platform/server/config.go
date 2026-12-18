// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

// Package server provides shared configuration, OAuth2 scope definitions,
// logging setup, and HTTP server wiring for OpenNSW platform deployments.
package server

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/OpenNSW/core/artifact/loaders"
	"github.com/OpenNSW/core/cors"
	"github.com/OpenNSW/core/database"
	"github.com/OpenNSW/core/notification"
	"github.com/OpenNSW/core/notification/providers"
	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/refid"
	"github.com/OpenNSW/core/remote"
	"github.com/OpenNSW/core/shared/validation"
	"github.com/OpenNSW/core/telemetry"
	"github.com/OpenNSW/core/temporal"

	"github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/catalog"
	nswstorage "github.com/OpenNSW/core/platform/storage"
)

// Config holds the generic configuration sections for a platform server.
// Hosts embed this struct with `yaml:",inline"` alongside their own sections
// and load it with github.com/OpenNSW/core/configyaml.
type Config struct {
	Server   HTTPConfig        `yaml:"server"`
	Database database.Config   `yaml:"db"`
	Temporal temporal.Config   `yaml:"temporal"`
	Storage  nswstorage.Config `yaml:"storage"`

	Authn authn.Config `yaml:"authn"`

	// Catalog maps the logical names used across configuration onto this
	// deployment's IdP token roles and OAuth2 client IDs. Required.
	Catalog catalog.Catalog `yaml:"catalog"`

	ArtifactLoader loaders.Config `yaml:"artifactLoader"`

	// Artifacts picks the manifest version new flows start on. Optional.
	Artifacts ArtifactsConfig `yaml:"artifacts"`

	CORS cors.Config `yaml:"cors"`

	// Services declares outbound endpoints and authentication.
	Services []remote.ServiceConfig `yaml:"services"`

	// Payment lists the payment methods fees can be paid with, each with its
	// gateway's config and payee mappings, plus the refid issuer for default
	// payment references. Optional: deployments that take no payments omit it.
	Payment PaymentConfig `yaml:"payment"`

	// RefID holds the reference ID formats REFID_GENERATOR and payment
	// references generate from. Optional: with no issuers, generation is
	// disabled and fails at run time.
	RefID refid.Config `yaml:"refid"`

	Notification NotificationConfig `yaml:"notification"`

	// Flows lists the workflows a person (users) or another system (clients)
	// may start on a case. Optional.
	Flows caseflow.Config `yaml:"flows"`

	Otel telemetry.Config `yaml:"otel"`
}

// HTTPConfig holds HTTP server settings.
type HTTPConfig struct {
	Port              int           `yaml:"port"`
	ServiceURL        string        `yaml:"serviceURL"`
	LogLevel          slog.Level    `yaml:"logLevel"`
	MaxRequestBytes   int64         `yaml:"maxRequestBytes"`
	ReadHeaderTimeout time.Duration `yaml:"readHeaderTimeout"`
	ReadTimeout       time.Duration `yaml:"readTimeout"`
	WriteTimeout      time.Duration `yaml:"writeTimeout"`
	IdleTimeout       time.Duration `yaml:"idleTimeout"`
}

// RecommendedMaxRequestBytes is the largest server.maxRequestBytes the server
// starts with without a warning.
const RecommendedMaxRequestBytes = 1 << 20

// RequestLimitAboveRecommended reports whether MaxRequestBytes exceeds
// RecommendedMaxRequestBytes.
func (s HTTPConfig) RequestLimitAboveRecommended() bool {
	return s.MaxRequestBytes > RecommendedMaxRequestBytes
}

// Validate checks that the HTTP server configuration is valid.
func (s HTTPConfig) Validate() error {
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", s.Port)
	}
	if s.ServiceURL == "" {
		return fmt.Errorf("server.serviceURL is required")
	}
	if err := validation.HTTPURL("server.serviceURL", s.ServiceURL); err != nil {
		return err
	}
	if s.MaxRequestBytes <= 0 {
		return fmt.Errorf("server.maxRequestBytes must be greater than zero")
	}
	if s.ReadHeaderTimeout <= 0 {
		return fmt.Errorf("server.readHeaderTimeout must be greater than zero")
	}
	if s.ReadTimeout <= 0 {
		return fmt.Errorf("server.readTimeout must be greater than zero")
	}
	if s.WriteTimeout <= 0 {
		return fmt.Errorf("server.writeTimeout must be greater than zero")
	}
	if s.IdleTimeout <= 0 {
		return fmt.Errorf("server.idleTimeout must be greater than zero")
	}
	return nil
}

// ArtifactsConfig controls how the server uses versioned artifact manifests.
type ArtifactsConfig struct {
	// ManifestVersion pins the manifest version new flows start on. 0 selects
	// the highest published version.
	ManifestVersion int `yaml:"manifestVersion"`

	// FileCacheBytes sets the in-memory artifact file cache size. 0 uses
	// core/artifact's default; a negative value disables caching.
	FileCacheBytes int `yaml:"fileCacheBytes"`
}

// Validate checks the artifacts configuration.
func (a ArtifactsConfig) Validate() error {
	if a.ManifestVersion < 0 {
		return fmt.Errorf("artifacts.manifestVersion must be 0 (the highest published) or a published version, got %d", a.ManifestVersion)
	}
	return nil
}

// PaymentConfig holds payment gateway configuration and the refid issuer used
// for default payment references.
type PaymentConfig struct {
	payment.Config `yaml:",inline"`
	// ReferenceIssuer is the refid issuer of the default payment reference
	// format (<issuer>/payment_ref), used for fees without a format of their own.
	ReferenceIssuer string `yaml:"referenceIssuer"`
}

// NotificationConfig holds the notification section of config.yaml.
// Optional: with no provider set, the server sends no email or SMS.
type NotificationConfig struct {
	Providers NotificationProviders `yaml:"providers"`
}

// NotificationProviders holds the config of each notification provider.
// Email and SMTP both send email, so at most one of them may be set.
type NotificationProviders struct {
	Email *providers.EmailConfig `yaml:"email"`
	SMTP  *providers.SMTPConfig  `yaml:"smtp"`
	SMS   *providers.SMSConfig   `yaml:"sms"`
}

// Validate reports a provider whose config is missing or invalid.
func (c NotificationConfig) Validate() error {
	_, err := c.Build()
	return err
}

// Build returns a provider for each configured block, ready to hand to
// notification.NewManager.
func (c NotificationConfig) Build() ([]notification.Provider, error) {
	if c.Providers.Email != nil && c.Providers.SMTP != nil {
		return nil, errors.New("email and smtp both send email: set one of them")
	}
	var built []notification.Provider
	if c.Providers.Email != nil {
		p, err := providers.NewEmailProvider(*c.Providers.Email)
		if err != nil {
			return nil, err
		}
		built = append(built, p)
	}
	if c.Providers.SMTP != nil {
		p, err := providers.NewSMTPProvider(*c.Providers.SMTP)
		if err != nil {
			return nil, err
		}
		built = append(built, p)
	}
	if c.Providers.SMS != nil {
		p, err := providers.NewSMSProvider(*c.Providers.SMS)
		if err != nil {
			return nil, err
		}
		built = append(built, p)
	}
	return built, nil
}

// Validate checks all generic platform configuration sections, including the
// APP_ENV=development guard on insecure TLS settings across authn, outbound
// services, and notification providers. On top of the underlying core/*
// validators, it requires explicit Postgres settings (port, sslMode, and
// positive pool bounds) and explicit CORS allowedMethods and allowedHeaders.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is required")
	}
	if err := c.Server.Validate(); err != nil {
		return fmt.Errorf("invalid server configuration: %w", err)
	}
	if err := validateDatabase(c.Database); err != nil {
		return fmt.Errorf("invalid database configuration: %w", err)
	}
	if err := c.Storage.Validate(); err != nil {
		return fmt.Errorf("invalid storage configuration: %w", err)
	}
	if err := c.Authn.Validate(); err != nil {
		return fmt.Errorf("invalid authn configuration: %w", err)
	}
	if err := c.Catalog.Validate(); err != nil {
		return fmt.Errorf("invalid catalog configuration: %w", err)
	}
	// Refuse to skip JWKS TLS verification outside development: a forged
	// signing-key response here means full JWT forgery / auth bypass.
	if c.Authn.InsecureSkipTLSVerify && !isDevEnvironment() {
		return fmt.Errorf("authn.insecureSkipTLSVerify: insecure TLS verification requested but APP_ENV is not \"development\" (unset or any other value is treated as production); refusing to start — provide a trusted certificate chain, or set APP_ENV=development for a non-production run")
	}
	if err := guardServicesConfigTLS(c.Services); err != nil {
		return err
	}
	if err := guardNotificationConfigTLS(c.Notification); err != nil {
		return err
	}
	return c.validateAuxiliary()
}

func (c *Config) validateAuxiliary() error {
	if err := c.Temporal.Validate(); err != nil {
		return fmt.Errorf("invalid temporal configuration: %w", err)
	}
	if err := validateCORS(c.CORS); err != nil {
		return fmt.Errorf("invalid CORS configuration: %w", err)
	}
	if err := c.Notification.Validate(); err != nil {
		return fmt.Errorf("invalid notification configuration: %w", err)
	}
	if err := c.ArtifactLoader.Validate(); err != nil {
		return fmt.Errorf("invalid artifact loader configuration: %w", err)
	}
	if err := c.Otel.Validate(); err != nil {
		return fmt.Errorf("invalid otel configuration: %w", err)
	}
	if err := c.Artifacts.Validate(); err != nil {
		return fmt.Errorf("invalid artifacts configuration: %w", err)
	}
	if err := c.Flows.Validate(&c.Catalog); err != nil {
		return fmt.Errorf("invalid flows configuration: %w", err)
	}
	return nil
}

// validateDatabase checks core/database's rules, restricts the driver to
// Postgres, and requires explicit Postgres port, sslMode, and pool bounds.
func validateDatabase(cfg database.Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.Driver != database.Postgres {
		return fmt.Errorf("unsupported database driver %q: only %q is supported", cfg.Driver, database.Postgres)
	}
	if p := cfg.Postgres.Port; p < 1 || p > 65535 {
		return fmt.Errorf("db.postgres.port must be between 1 and 65535, got %d", p)
	}
	if cfg.Postgres.SSLMode == "" {
		return fmt.Errorf("db.postgres.sslMode is required")
	}
	pool := cfg.Postgres.Pool
	for _, f := range []struct {
		key   string
		value int
	}{
		{"db.postgres.pool.maxOpenConns", pool.MaxOpenConns},
		{"db.postgres.pool.maxIdleConns", pool.MaxIdleConns},
		{"db.postgres.pool.maxConnLifetimeSeconds", pool.MaxConnLifetimeSeconds},
	} {
		if f.value <= 0 {
			return fmt.Errorf("%s must be greater than zero, got %d", f.key, f.value)
		}
	}
	return nil
}

func validateCORS(c cors.Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if len(c.AllowedMethods) == 0 {
		return fmt.Errorf("cors.allowedMethods is required")
	}
	if len(c.AllowedHeaders) == 0 {
		return fmt.Errorf("cors.allowedHeaders is required")
	}
	return nil
}

func guardServicesConfigTLS(services []remote.ServiceConfig) error {
	for _, s := range services {
		if s.Auth != nil && s.Auth.OAuth2 != nil && s.Auth.OAuth2.InsecureSkipTLSVerify && !isDevEnvironment() {
			return fmt.Errorf("services service %q auth.oauth2.insecureSkipTLSVerify: APP_ENV is not \"development\" (unset or any other value is treated as production); refusing to start", s.ID)
		}
	}
	return nil
}

func guardNotificationConfigTLS(n NotificationConfig) error {
	if n.Providers.Email != nil && n.Providers.Email.Auth.OAuth2 != nil && n.Providers.Email.Auth.OAuth2.InsecureSkipTLSVerify && !isDevEnvironment() {
		return fmt.Errorf("notification.providers.email.auth.oauth2.insecureSkipTLSVerify: APP_ENV is not \"development\" (unset or any other value is treated as production); refusing to start")
	}
	return nil
}

func isDevEnvironment() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "development")
}
