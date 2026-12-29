// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"errors"
	"testing"
)

func TestCheckData(t *testing.T) {
	for _, data := range []string{`{}`, `{"k":"v","n":[1,{"x":null}]}`} {
		if err := checkData([]byte(data)); err != nil {
			t.Errorf("expected %s to be accepted, got %v", data, err)
		}
	}
	for _, data := range []string{`[]`, `null`, `"x"`, `{`} {
		if err := checkData([]byte(data)); !errors.Is(err, ErrInvalidCompanyData) {
			t.Errorf("expected %s to be refused, got %v", data, err)
		}
	}
}
