// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package company

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The most characters company_records' columns hold.
const (
	maxIDLength       = 100
	maxNameLength     = 255
	maxOUHandleLength = 255
)

// newIDPattern is the form of a new company's ID: lowercase letters and digits in groups
// joined by single hyphens, such as acme-pvt-ltd.
var newIDPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// validNewID reports whether id has the form of a new company's ID. It is checked only where
// companies are created through the API, so companies whose IDs predate the rule keep working.
func validNewID(id string) bool {
	return newIDPattern.MatchString(id)
}

// checkText refuses, with ErrInvalidCompanyData naming field, a value that is longer than max
// characters, is not valid UTF-8 or holds a NUL character, none of which the database stores.
func checkText(field, value string, maxLen int) error {
	if err := checkStorable(field, value); err != nil {
		return err
	}
	if utf8.RuneCountInString(value) > maxLen {
		return fmt.Errorf("%w: %s is longer than %d characters", ErrInvalidCompanyData, field, maxLen)
	}
	return nil
}

// checkStorable refuses, with ErrInvalidCompanyData naming field, a value that is not valid
// UTF-8 or holds a NUL character.
func checkStorable(field, value string) error {
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return fmt.Errorf("%w: %s holds a NUL character or invalid UTF-8", ErrInvalidCompanyData, field)
	}
	return nil
}

// checkData refuses, with ErrInvalidCompanyData, data that is not a JSON object or holds a
// NUL character in a key or string, which the database's jsonb does not store.
func checkData(data json.RawMessage) error {
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return fmt.Errorf("%w: data must be a JSON object", ErrInvalidCompanyData)
	}
	if hasNUL(object) {
		return fmt.Errorf("%w: data holds a NUL character", ErrInvalidCompanyData)
	}
	return nil
}

// hasNUL reports whether a decoded JSON value holds a NUL character in any key or string.
func hasNUL(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case map[string]any:
		for key, item := range v {
			if strings.ContainsRune(key, 0) || hasNUL(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasNUL(item) {
				return true
			}
		}
	}
	return false
}
