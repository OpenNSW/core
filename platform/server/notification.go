// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"fmt"
	"log/slog"

	"github.com/OpenNSW/core/notification"
	"github.com/OpenNSW/core/taskflow/extensions"

	"github.com/OpenNSW/core/platform/tasks/extensions/notify"
)

// registerNotify wires the notification task extension onto reg. When
// notification.providers configures no providers, the extension is installed
// with a nil manager so notifications are disabled.
func registerNotify(reg *extensions.Registry, cfg NotificationConfig, loader registryTemplateProvider) error {
	notifProviders, err := cfg.Build()
	if err != nil {
		return fmt.Errorf("notification providers: %w", err)
	}
	if len(notifProviders) == 0 {
		slog.Warn("notifications disabled: notification.providers sets no provider")
		err = notify.Register(reg, nil, loader)
	} else {
		var notifManager *notification.Manager
		if notifManager, err = notification.NewManager(notifProviders...); err != nil {
			return fmt.Errorf("notification manager: %w", err)
		}
		err = notify.Register(reg, notifManager, loader)
	}
	if err != nil {
		return fmt.Errorf("register notification extension: %w", err)
	}
	return nil
}
