// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import "github.com/OpenNSW/core/platform/audit"

// The audit event and target type of a company create or update.
const (
	AuditEvent  audit.EventType  = "COMPANY_EVENT"
	AuditTarget audit.TargetType = "COMPANY"
)
