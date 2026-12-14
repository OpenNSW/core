// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/OpenNSW/core/artifact/loaders"
	"github.com/OpenNSW/core/artifact/loaders/local"
	"github.com/OpenNSW/core/cors"
	"github.com/OpenNSW/core/database"
	"github.com/OpenNSW/core/notification/providers"
	"github.com/OpenNSW/core/remote"
	"github.com/OpenNSW/core/remote/auth"
	"github.com/OpenNSW/core/storage"
	"github.com/OpenNSW/core/storage/drivers"
	"github.com/OpenNSW/core/telemetry"
	"github.com/OpenNSW/core/temporal"

	"github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/catalog"
	nswstorage "github.com/OpenNSW/core/platform/storage"
)

func validConfig(t *testing.T) *Config {
	t.Helper()
	keyset := "k1:" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	return &Config{
		Server: HTTPConfig{
			Port:              8080,
			ServiceURL:        "http://localhost:8080",
			LogLevel:          slog.LevelInfo,
			MaxRequestBytes:   1 << 20,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
		Database: database.Config{
			Driver: database.Postgres,
			Postgres: &database.PostgresConfig{
				Host:     "localhost",
				Port:     5432,
				User:     "app",
				Password: "test-password",
				Name:     "app",
				SSLMode:  "disable",
				Pool: database.PoolConfig{
					MaxOpenConns:           10,
					MaxIdleConns:           5,
					MaxConnLifetimeSeconds: 300,
				},
			},
		},
		Temporal: temporal.Config{
			Host:      "localhost",
			Port:      7233,
			Namespace: "default",
		},
		Storage: nswstorage.Config{
			Config: storage.Config{
				Type: storage.TypeLocal,
				Local: drivers.LocalConfig{
					BaseDir:   "/tmp/storage",
					PublicURL: "http://localhost:8080",
					PutSecret: "test-put-secret",
				},
				PresignTTLSeconds: 300,
			},
			TokenKeyset:          keyset,
			AllowedUploadTypes:   []string{"application/pdf"},
			InlineTypes:          []string{"application/pdf"},
			MaxUploadBytes:       10 << 20,
			UploadTypeExtensions: map[string][]string{"application/pdf": {".pdf"}},
		},
		Authn: authn.Config{
			JWKSURL:  "https://idp.example.com/.well-known/jwks.json",
			Issuer:   "https://idp.example.com",
			Audience: "platform-api",
		},
		Catalog: catalog.Catalog{
			Roles: map[string]string{"officer": "Officer"},
		},
		ArtifactLoader: loaders.Config{
			Type:  loaders.TypeLocal,
			Local: local.Config{Root: t.TempDir()},
		},
		CORS: cors.Config{
			AllowedOrigins: []string{"http://localhost:3000"},
			AllowedMethods: []string{"GET", "POST"},
			AllowedHeaders: []string{"Authorization", "Content-Type"},
		},
		Otel: telemetry.Config{},
	}
}

func TestConfig_Validate(t *testing.T) {
	if err := validConfig(t).Validate(); err != nil {
		t.Fatalf("validConfig(t).Validate() = %v, want nil", err)
	}

	t.Run("nil config", func(t *testing.T) {
		var cfg *Config
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "config is required") {
			t.Fatalf("err = %v, want config is required error", err)
		}
	})

	t.Run("invalid port", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Server.Port = 0
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "server.port") {
			t.Fatalf("err = %v, want server.port error", err)
		}
	})

	t.Run("invalid serviceURL", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Server.ServiceURL = "ftp://example.com"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "server.serviceURL") {
			t.Fatalf("err = %v, want server.serviceURL error", err)
		}
	})

	t.Run("invalid HTTP limits and timeouts", func(t *testing.T) {
		cases := []struct {
			name    string
			mutate  func(*HTTPConfig)
			wantErr string
		}{
			{"maxRequestBytes", func(h *HTTPConfig) { h.MaxRequestBytes = 0 }, "server.maxRequestBytes"},
			{"readHeaderTimeout", func(h *HTTPConfig) { h.ReadHeaderTimeout = 0 }, "server.readHeaderTimeout"},
			{"readTimeout", func(h *HTTPConfig) { h.ReadTimeout = 0 }, "server.readTimeout"},
			{"writeTimeout", func(h *HTTPConfig) { h.WriteTimeout = 0 }, "server.writeTimeout"},
			{"idleTimeout", func(h *HTTPConfig) { h.IdleTimeout = 0 }, "server.idleTimeout"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := validConfig(t)
				tc.mutate(&cfg.Server)
				if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %s error", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("unsupported database driver", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Database = database.Config{
			Driver: database.SQLite,
			SQLite: &database.SQLiteConfig{Path: ":memory:"},
		}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "unsupported database driver") {
			t.Fatalf("err = %v, want unsupported database driver error", err)
		}
	})

	t.Run("invalid postgres port", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Database.Postgres.Port = 0
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "db.postgres.port") {
			t.Fatalf("err = %v, want db.postgres.port error", err)
		}
	})

	t.Run("missing postgres sslMode", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Database.Postgres.SSLMode = ""
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "db.postgres.sslMode") {
			t.Fatalf("err = %v, want sslMode error", err)
		}
	})

	t.Run("missing postgres pool limit", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Database.Postgres.Pool.MaxOpenConns = 0
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "db.postgres.pool.maxOpenConns") {
			t.Fatalf("err = %v, want maxOpenConns error", err)
		}
	})

	t.Run("missing CORS methods", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.CORS.AllowedMethods = nil
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "cors.allowedMethods") {
			t.Fatalf("err = %v, want cors.allowedMethods error", err)
		}
	})

	t.Run("negative manifestVersion", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Artifacts.ManifestVersion = -1
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "artifacts.manifestVersion") {
			t.Fatalf("err = %v, want manifestVersion error", err)
		}
	})

	t.Run("email and smtp conflict", func(t *testing.T) {
		cfg := validConfig(t)
		cfg.Notification = NotificationConfig{
			Providers: NotificationProviders{
				Email: &providers.EmailConfig{},
				SMTP:  &providers.SMTPConfig{},
			},
		}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "email and smtp") {
			t.Fatalf("err = %v, want email and smtp conflict", err)
		}
	})
}

func TestConfig_InsecureTLSGuard(t *testing.T) {
	t.Run("authn insecure TLS rejected in production", func(t *testing.T) {
		t.Setenv("APP_ENV", "")
		cfg := validConfig(t)
		cfg.Authn.InsecureSkipTLSVerify = true
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "authn.insecureSkipTLSVerify") {
			t.Fatalf("err = %v, want insecureSkipTLSVerify rejection", err)
		}
	})

	t.Run("authn insecure TLS allowed in development", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		cfg := validConfig(t)
		cfg.Authn.InsecureSkipTLSVerify = true
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want nil in development", err)
		}
	})

	t.Run("service oauth2 insecure TLS rejected in production", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		cfg := validConfig(t)
		cfg.Services = []remote.ServiceConfig{{
			ID:  "svc-a",
			URL: "https://svc-a.example.com",
			Auth: &auth.Config{
				OAuth2: &auth.OAuth2Config{
					InsecureSkipTLSVerify: true,
				},
			},
		}}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "svc-a") {
			t.Fatalf("err = %v, want service insecureSkipTLSVerify rejection", err)
		}
	})

	t.Run("notification email oauth2 insecure TLS rejected in production", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		cfg := validConfig(t)
		cfg.Notification = NotificationConfig{
			Providers: NotificationProviders{
				Email: &providers.EmailConfig{
					BaseURL:  "https://mail.example.com",
					SMTPHost: "smtp.example.com",
					SMTPPort: 587,
					Sender:   "noreply@example.com",
					Auth: auth.Config{
						Type: auth.TypeOAuth2,
						OAuth2: &auth.OAuth2Config{
							TokenURL:              "https://idp.example.com/token",
							ClientID:              "mailer",
							ClientSecret:          "secret",
							InsecureSkipTLSVerify: true,
						},
					},
				},
			},
		}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "notification.providers.email.auth.oauth2.insecureSkipTLSVerify") {
			t.Fatalf("err = %v, want notification email insecureSkipTLSVerify rejection", err)
		}
	})

	t.Run("notification email oauth2 insecure TLS allowed in development", func(t *testing.T) {
		t.Setenv("APP_ENV", "development")
		cfg := validConfig(t)
		cfg.Notification = NotificationConfig{
			Providers: NotificationProviders{
				Email: &providers.EmailConfig{
					BaseURL:  "https://mail.example.com",
					SMTPHost: "smtp.example.com",
					SMTPPort: 587,
					Sender:   "noreply@example.com",
					Auth: auth.Config{
						Type: auth.TypeOAuth2,
						OAuth2: &auth.OAuth2Config{
							TokenURL:              "https://idp.example.com/token",
							ClientID:              "mailer",
							ClientSecret:          "secret",
							InsecureSkipTLSVerify: true,
						},
					},
				},
			},
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want nil in development", err)
		}
	})
}

func TestHTTPConfig_RequestLimitAboveRecommended(t *testing.T) {
	if (HTTPConfig{MaxRequestBytes: RecommendedMaxRequestBytes}).RequestLimitAboveRecommended() {
		t.Fatal("exact recommended limit should not be flagged as above")
	}
	if !(HTTPConfig{MaxRequestBytes: RecommendedMaxRequestBytes + 1}).RequestLimitAboveRecommended() {
		t.Fatal("limit above recommended should be flagged")
	}
}

func TestNotificationConfig_Build(t *testing.T) {
	t.Run("empty builds no providers", func(t *testing.T) {
		got, err := (NotificationConfig{}).Build()
		if err != nil {
			t.Fatalf("Build() error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("len(providers) = %d, want 0", len(got))
		}
	})

	t.Run("smtp and sms build together", func(t *testing.T) {
		cfg := NotificationConfig{
			Providers: NotificationProviders{
				SMTP: &providers.SMTPConfig{
					Host:   "smtp.example.com",
					Sender: "noreply@example.com",
				},
				SMS: &providers.SMSConfig{
					BaseURL:  "https://sms.example.com",
					SIDCode:  "0123",
					UserName: "user",
					Password: "secret",
				},
			},
		}
		got, err := cfg.Build()
		if err != nil {
			t.Fatalf("Build() error = %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("len(providers) = %d, want 2", len(got))
		}
	})
}
