// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"io"
	"log/slog"
	"os"

	"github.com/OpenNSW/core/httputil"
	"github.com/OpenNSW/core/telemetry"
	telemetrylogging "github.com/OpenNSW/core/telemetry/logging"

	"github.com/OpenNSW/core/platform/systemlog"
)

// ConfigureLogging installs the trace-aware slog handler at level as the
// process default and wires httputil's correlation ID hook to
// telemetry.TraceID, so the correlationId returned in error responses matches
// trace_id in server logs.
func ConfigureLogging(level slog.Level) {
	configureLogging(level, os.Stdout)
}

// logAuditExportStatus reports when audit records will not be retained
// because OTLP log export is off.
func logAuditExportStatus(cfg *Config, exportEnabled bool) {
	if !exportEnabled {
		level := slog.LevelWarn
		if cfg.Server.LogLevel > level {
			level = cfg.Server.LogLevel
		}
		slog.Log(context.Background(), level,
			"otel log export is off: audit records (category=audit) are not retained")
	}
}

func configureLogging(level slog.Level, dest io.Writer, extras ...slog.Handler) {
	opts := &slog.HandlerOptions{
		AddSource: level <= slog.LevelDebug,
		Level:     level,
	}
	handlers := []slog.Handler{
		systemlog.StampCategory(telemetrylogging.NewHandler(slog.NewTextHandler(dest, opts))),
	}
	for _, h := range extras {
		if h != nil {
			// otelslog reports every level as enabled. Without this filter,
			// MultiHandler.Enabled is true for DEBUG even when logLevel is
			// INFO, so those records are exported and debug-gated payload
			// logging turns on. OTLP log records carry the OTel span context
			// directly; StampCategory tags plain lines as system.
			handlers = append(handlers, &levelFilter{
				min:  level,
				next: systemlog.StampCategory(h),
			})
		}
	}
	var logHandler slog.Handler
	if len(handlers) == 1 {
		logHandler = handlers[0]
	} else {
		logHandler = slog.NewMultiHandler(handlers...)
	}
	slog.SetDefault(slog.New(logHandler))
	httputil.CorrelationIDFunc = telemetry.TraceID
}

// auditExportHandler returns the OTLP slog handler for audit. Audit is its
// own channel and is not filtered by server.logLevel.
func auditExportHandler(_ *Config, otlp slog.Handler) slog.Handler {
	return otlp
}

// levelFilter drops records below min before they reach next. Enabled must
// agree with Handle so slog skips building a record the handler will ignore.
type levelFilter struct {
	min  slog.Level
	next slog.Handler
}

func (h *levelFilter) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.next.Enabled(ctx, level)
}

func (h *levelFilter) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < h.min {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h *levelFilter) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &levelFilter{min: h.min, next: h.next.WithAttrs(attrs)}
}

func (h *levelFilter) WithGroup(name string) slog.Handler {
	return &levelFilter{min: h.min, next: h.next.WithGroup(name)}
}
