// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package user

import (
	"encoding/json"
	"time"
)

// Record represents a user's persisted profile.
// This model intentionally excludes roles; roles are derived from the authentication principal.
type Record struct {
	ID          string          `json:"id"`
	IDPUserID   string          `json:"idpUserId"`
	Email       string          `json:"email"`
	PhoneNumber string          `json:"phoneNumber"`
	OUID        string          `json:"ouId"`
	OUHandle    string          `json:"ouHandle"`
	Data        json.RawMessage `json:"data"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}
