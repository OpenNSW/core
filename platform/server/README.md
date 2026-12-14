# platform/server

Shared configuration, OAuth2 scope definitions, and logging setup for OpenNSW
platform servers.

## What is included

- `Config` (`config.go`): generic `config.yaml` sections (`server`, `db`,
  `temporal`, `storage`, `authn`, `catalog`, `artifactLoader`, `artifacts`,
  `cors`, `services`, `payment`, `refid`, `notification`, `flows`, `otel`)
  embeddable via `yaml:",inline"`, with `Validate()` and production TLS guards.
- `Scopes` (`scopes.go`): neutral default OAuth2 scope names (`DefaultScopes()`)
  for built-in platform routes, overridable per deployment, with `Validate()`.
- `ConfigureLogging` (`logging.go`): trace-aware `slog` handler for a given
  `slog.Level`, wired to `core/telemetry` and `httputil.CorrelationIDFunc`.
