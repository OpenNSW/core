// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OpenNSW/core/database"
	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/refid"
)

func TestDatabaseHelpers_ErrorAndNilGuards(t *testing.T) {
	if _, _, err := openDatabase(context.Background(), database.Config{Driver: database.SQLite}); err == nil || !strings.Contains(err.Error(), "unsupported database driver") {
		t.Fatalf("openDatabase(sqlite) = %v, want unsupported driver error", err)
	}
	if err := closeDatabase(nil); err != nil {
		t.Fatalf("closeDatabase(nil) = %v, want nil", err)
	}
	if err := healthCheckDatabase(context.Background(), nil); err == nil {
		t.Fatal("healthCheckDatabase(nil) = nil, want error")
	}
}

func TestInitRefIDs_EmptyConfigDisablesGeneration(t *testing.T) {
	reg, err := initRefIDs(refid.Config{}, nil)
	if err != nil {
		t.Fatalf("initRefIDs empty = %v", err)
	}
	_, err = reg.Generate(context.Background(), "ISSUER", "payment_ref", nil)
	if !errors.Is(err, refid.ErrUnknownIssuer) {
		t.Fatalf("Generate err = %v, want ErrUnknownIssuer", err)
	}
}

func TestInitPayment(t *testing.T) {
	t.Run("no methods skips payment service", func(t *testing.T) {
		svc, err := initPayment(PaymentConfig{}, buildOptions{}, nil, disabledRefIDs{})
		if err != nil || svc != nil {
			t.Fatalf("initPayment(empty) = (%v, %v), want (nil, nil)", svc, err)
		}
	})

	t.Run("methods without issuer fails", func(t *testing.T) {
		cfg := PaymentConfig{
			Config: payment.Config{
				Methods: []payment.MethodConfig{{GatewayInfo: payment.GatewayInfo{ID: "gw"}}},
			},
		}
		_, err := initPayment(cfg, buildOptions{}, nil, disabledRefIDs{})
		if err == nil || !strings.Contains(err.Error(), "payment.referenceIssuer is required") {
			t.Fatalf("err = %v, want referenceIssuer required error", err)
		}
	})

	t.Run("configured issuer builds service", func(t *testing.T) {
		cfg := PaymentConfig{
			Config: payment.Config{
				Methods: []payment.MethodConfig{{GatewayInfo: payment.GatewayInfo{ID: "gw"}}},
			},
			ReferenceIssuer: "ACME",
		}
		svc, err := initPayment(cfg, buildOptions{}, nil, disabledRefIDs{})
		if err != nil || svc == nil {
			t.Fatalf("initPayment(configured) = (%v, %v), want non-nil service", svc, err)
		}
	})

	t.Run("failing gateway factory returns registry error", func(t *testing.T) {
		cfg := PaymentConfig{
			Config: payment.Config{
				Methods: []payment.MethodConfig{{GatewayInfo: payment.GatewayInfo{ID: "gw", IsActive: true}}},
			},
			ReferenceIssuer: "ACME",
		}
		_, err := initPayment(cfg, buildOptions{
			paymentGateways: map[string]payment.Factory{
				"gw": func(func(any) error) (payment.Gateway, error) {
					return nil, errors.New("bad gateway config")
				},
			},
		}, nil, disabledRefIDs{})
		if err == nil || !strings.Contains(err.Error(), "failed to load payment registry") {
			t.Fatalf("err = %v, want registry error", err)
		}
	})
}
