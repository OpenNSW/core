// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"encoding/json"
	"fmt"
)

// checkData refuses, with ErrInvalidCompanyData, data that is not a JSON object.
func checkData(data json.RawMessage) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return fmt.Errorf("%w: data must be a JSON object", ErrInvalidCompanyData)
	}
	return nil
}
