// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"errors"
	"fmt"
	"strings"

	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/refid"
	"gorm.io/gorm"

	nswpayment "github.com/OpenNSW/core/platform/payment"
)

// initPayment initializes the payment service when payment.methods is
// configured. Deployments that take no payments omit payment.methods and get
// a nil service.
func initPayment(cfg PaymentConfig, o buildOptions, gormDB *gorm.DB, refIDs refid.Registry) (payment.Service, error) {
	if len(cfg.Methods) == 0 {
		return nil, nil
	}
	issuer := strings.TrimSpace(cfg.ReferenceIssuer)
	if issuer == "" {
		return nil, errors.New("payment.referenceIssuer is required when payment.methods is configured")
	}
	paymentRepo := payment.NewRepository(gormDB)
	paymentRegistry, err := payment.NewRegistry(cfg.Config, o.paymentGateways)
	if err != nil {
		return nil, fmt.Errorf("failed to load payment registry: %w", err)
	}
	return payment.NewService(paymentRepo, paymentRegistry, nswpayment.NewRefGenerator(refIDs, issuer)), nil
}
