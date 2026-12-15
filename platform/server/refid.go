// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/OpenNSW/core/refid"
	refidpg "github.com/OpenNSW/core/refid/store/postgres"
)

// initRefIDs builds the registry that REFID_GENERATOR steps and payment
// references generate from. NewRegistry compiles every configured format up
// front, so a malformed refid section stops startup.
func initRefIDs(cfg refid.Config, sqlDB *sql.DB) (refid.Registry, error) {
	if len(cfg.Issuers) == 0 {
		slog.Info("reference ID generation not configured; REFID_GENERATOR " +
			"steps and payments fail until config.yaml defines refid.issuers")
		return disabledRefIDs{}, nil
	}

	sequences, err := refidpg.NewSequence(sqlDB)
	if err != nil {
		return nil, fmt.Errorf("failed to create refid sequence store: %w", err)
	}
	randoms, err := refidpg.NewRandom(sqlDB)
	if err != nil {
		return nil, fmt.Errorf("failed to create refid random store: %w", err)
	}

	registry, err := refid.NewRegistry(cfg,
		refid.WithSequenceStore(sequences),
		refid.WithRandomStore(randoms),
	)
	if err != nil {
		return nil, fmt.Errorf("invalid refid config: %w", err)
	}
	slog.Info("reference ID generation configured", "issuers", len(cfg.Issuers))
	return registry, nil
}

// disabledRefIDs is the registry for a deployment with no refid section.
type disabledRefIDs struct{}

func (disabledRefIDs) Generate(_ context.Context, issuer, idType string, _ map[string]string) (string, error) {
	return "", fmt.Errorf("%w: config.yaml has no refid issuers configured, so (%q, %q) cannot be generated",
		refid.ErrUnknownIssuer, issuer, idType)
}
