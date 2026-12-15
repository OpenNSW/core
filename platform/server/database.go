// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/OpenNSW/core/database"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" driver core/database opens Postgres with
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	dbOpenTimeout        = 10 * time.Second
	dbHealthCheckTimeout = 5 * time.Second
)

// openDatabase opens the Postgres connection pool via core/database and wraps
// it in a private GORM handle for internal packages that still require
// *gorm.DB. Only the Postgres driver is supported.
func openDatabase(ctx context.Context, cfg database.Config) (*sql.DB, *gorm.DB, error) {
	if cfg.Driver != database.Postgres {
		return nil, nil, fmt.Errorf("unsupported database driver %q: only %q is supported", cfg.Driver, database.Postgres)
	}

	openCtx, cancel := context.WithTimeout(ctx, dbOpenTimeout)
	defer cancel()

	sqlDB, err := database.New(openCtx, cfg)
	if err != nil {
		return nil, nil, err
	}

	gormDB, err := openGorm(sqlDB)
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, err
	}

	return sqlDB, gormDB, nil
}

func openGorm(sqlDB *sql.DB) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		// database.New has already pinged with ctx; GORM's own ping ignores it.
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Error),
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
		TranslateError: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize gorm: %w", err)
	}
	return db, nil
}

func closeDatabase(sqlDB *sql.DB) error {
	if sqlDB == nil {
		return nil
	}
	if err := sqlDB.Close(); err != nil {
		return fmt.Errorf("failed to close database: %w", err)
	}
	slog.Info("database connection closed")
	return nil
}

func healthCheckDatabase(ctx context.Context, sqlDB *sql.DB) error {
	if sqlDB == nil {
		return fmt.Errorf("database is nil")
	}
	checkCtx, cancel := context.WithTimeout(ctx, dbHealthCheckTimeout)
	defer cancel()
	return database.HealthCheck(checkCtx, sqlDB)
}
