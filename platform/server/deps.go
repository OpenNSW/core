// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"database/sql"
	"net/http"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/refid"
	"github.com/OpenNSW/core/remote"
	"github.com/OpenNSW/core/taskflow/orchestrator"
	"github.com/OpenNSW/core/taskflow/store"

	nswaudit "github.com/OpenNSW/core/platform/audit"
	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/cases"
	"github.com/OpenNSW/core/platform/catalog"
	"github.com/OpenNSW/core/platform/profile/company"
	"github.com/OpenNSW/core/platform/profile/user"
	nswstorage "github.com/OpenNSW/core/platform/storage"
	"github.com/OpenNSW/core/platform/tasks/systemcaller"
)

// PluginDeps provides the platform dependencies available when registering
// host-specific task plugins (before Temporal workers start).
type PluginDeps struct {
	SQLDB     *sql.DB
	Remote    *remote.Manager
	Storage   nswstorage.Service
	Company   company.Service
	RefIDs    refid.Registry
	Artifacts *artifact.Set
	TaskStore store.TaskStore
	Catalog   *catalog.Catalog
}

// ServiceDeps provides the platform dependencies available when wiring
// host-specific domain services and caseflow callbacks (after the task
// orchestrator is built, before the parent workflow worker starts).
type ServiceDeps struct {
	SQLDB       *sql.DB
	Artifacts   *artifact.Set
	Catalog     *catalog.Catalog
	Flows       *caseflow.Service
	Cases       *cases.Service
	Company     company.Service
	UserProfile user.Service
	TaskStore   store.TaskStore
	TaskManager *orchestrator.TaskManager
	SystemTasks systemcaller.Completer
	Auditor     nswaudit.Auditor
}

// RouteAuth wraps HTTP handlers with platform authentication, OAuth2 scope
// enforcement, and optional task-level authorization.
type RouteAuth struct {
	RequireAuth  func(http.Handler) http.Handler
	RequireScope func(scope string) func(http.Handler) http.Handler
	TaskAuthz    func(http.Handler) http.Handler
}

// Require wraps h with JWT authentication followed by the given OAuth2 scope
// gate.
func (a RouteAuth) Require(scope string, h http.Handler) http.Handler {
	return a.RequireAuth(a.RequireScope(scope)(h))
}

// RouteDeps provides the platform dependencies available when mounting
// host-specific HTTP routes.
type RouteDeps struct {
	ServiceDeps
	Mux  *http.ServeMux
	Auth RouteAuth
}
