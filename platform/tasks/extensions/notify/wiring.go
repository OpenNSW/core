// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package notify

import (
	"fmt"

	"github.com/OpenNSW/core/taskflow/extensions"
)

// Extension ids. These must match the ExtensionConfig.id values declared in the
// SubTaskTemplate JSON configs loaded into the artifact registry.
const (
	ExtNotification = "notification"
)

// Register installs the notification task extension on reg. The notification
// extension dispatches SMS/email as a side-effect of a step completing. A nil s
// turns notifications off: the extension still runs but sends nothing. loader
// must be non-nil; it resolves template_id documents.
func Register(reg *extensions.Registry, s sender, loader templateLoader) error {
	if reg == nil {
		return fmt.Errorf("extensions: registry is nil")
	}
	if loader == nil {
		return fmt.Errorf("extensions: template loader is nil")
	}

	if err := reg.Register(ExtNotification, NewNotificationExtension(s, loader)); err != nil {
		return fmt.Errorf("extensions: register %s: %w", ExtNotification, err)
	}
	return nil
}
