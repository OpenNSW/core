// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package payloadschema

import (
	"fmt"

	"github.com/OpenNSW/core/taskflow/extensions"
)

// ExtPayloadSchema is the extension id; it must match the ExtensionConfig.id
// declared in the step template JSON configs.
const ExtPayloadSchema = "payload_schema"

// Register installs the payload schema validation extension on reg.
// formOf reads forms from the artifacts, namespaceOf the output namespace of a
// step template, and searchValidators checks the values of search fields: a
// form naming a search service it has no validator for fails every submission.
func Register(reg *extensions.Registry, formOf FormOf, namespaceOf NamespaceOf, searchValidators SearchValidators) error {
	if reg == nil {
		return fmt.Errorf("payload schema: registry is nil")
	}
	if formOf == nil || namespaceOf == nil {
		return fmt.Errorf("payload schema: form and namespace lookups are required")
	}
	if err := reg.Register(ExtPayloadSchema, NewExtension(formOf, namespaceOf, searchValidators)); err != nil {
		return fmt.Errorf("payload schema: register %s: %w", ExtPayloadSchema, err)
	}
	return nil
}
