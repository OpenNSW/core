// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/authz"
	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/remote"
	"github.com/OpenNSW/core/staticdata"
	"github.com/OpenNSW/core/taskflow/orchestrator"
	"github.com/OpenNSW/core/telemetry"
	"github.com/OpenNSW/core/temporal"
	workflow "github.com/OpenNSW/core/workflow"

	nswaudit "github.com/OpenNSW/core/platform/audit"
	nswauthn "github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/caseflow"
	"github.com/OpenNSW/core/platform/caseparty"
	"github.com/OpenNSW/core/platform/cases"
	"github.com/OpenNSW/core/platform/catalog"
	platformmetrics "github.com/OpenNSW/core/platform/metrics"
	nswpayment "github.com/OpenNSW/core/platform/payment"
	"github.com/OpenNSW/core/platform/profile"
	"github.com/OpenNSW/core/platform/profile/company"
	"github.com/OpenNSW/core/platform/profile/user"
	nswstorage "github.com/OpenNSW/core/platform/storage"
	"github.com/OpenNSW/core/platform/storage/fileaccess"
	"github.com/OpenNSW/core/platform/tasks"
	"github.com/OpenNSW/core/platform/tasks/authzgate"
	taskauthzext "github.com/OpenNSW/core/platform/tasks/extensions/authz"
	"github.com/OpenNSW/core/platform/tasks/systemcaller"
	"github.com/OpenNSW/core/platform/tasktypes"
	"github.com/OpenNSW/core/platform/workflowadmin"
)

const warmStopTimeout = 5 * time.Second

// App contains an initialized HTTP server and its ordered shutdown hook.
type App struct {
	Server *http.Server
	close  func() error
}

// Close releases all host and platform resources in reverse startup order.
func (a *App) Close() error {
	if a == nil || a.close == nil {
		return nil
	}
	return a.close()
}

// Build initializes all platform subsystems, executes host extension hooks,
// mounts routes, and returns a ready-to-serve App. If initialization fails at
// any stage, Build logs the error, cleans up already-started resources, and
// flushes telemetry before returning.
func Build(ctx context.Context, cfg *Config, opts ...Option) (app *App, err error) {
	if cfg == nil {
		return nil, errors.New("server config cannot be nil")
	}
	o := defaultBuildOptions(cfg)
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if err := o.scopes.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scopes: %w", err)
	}

	// Stage 0: Logging & Telemetry
	configureLogging(cfg.Server.LogLevel, os.Stdout)
	var (
		tel      *telemetry.Provider
		cleanups []func() error
	)
	addCleanup := func(fn func() error) {
		cleanups = append(cleanups, fn)
	}
	defer func() {
		if err == nil {
			return
		}
		slog.Error("failed to bootstrap application", "error", err)
		for i := len(cleanups) - 1; i >= 0; i-- {
			_ = cleanups[i]()
		}
		if tel != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			shutdownErr := tel.Shutdown(shutdownCtx)
			configureLogging(cfg.Server.LogLevel, os.Stdout)
			if shutdownErr != nil {
				slog.Error("failed to shut down telemetry", "error", shutdownErr)
			}
		}
	}()

	tel, err = telemetry.Start(ctx, cfg.Otel)
	if err != nil {
		return nil, fmt.Errorf("failed to start telemetry: %w", err)
	}
	exportLogs := tel.SlogHandler()
	configureLogging(cfg.Server.LogLevel, os.Stdout, exportLogs)
	if err := tel.StartRuntimeMetrics(); err != nil {
		return nil, fmt.Errorf("failed to start runtime metrics: %w", err)
	}
	logStartupSummary(cfg)

	// Stage 1: Database & Audit Logger
	sqlDB, gormDB, err := openDatabase(ctx, cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	addCleanup(func() error { return closeDatabase(sqlDB) })

	if err := healthCheckDatabase(ctx, sqlDB); err != nil {
		return nil, fmt.Errorf("database health check failed: %w", err)
	}
	unregisterDBStats, err := tel.RegisterDBStats(sqlDB, "main")
	if err != nil {
		return nil, fmt.Errorf("failed to register db pool metrics: %w", err)
	}
	addCleanup(func() error {
		if err := unregisterDBStats(); err != nil {
			return fmt.Errorf("failed to unregister db pool metrics: %w", err)
		}
		return nil
	})

	var auditLogger *slog.Logger
	if h := auditExportHandler(cfg, exportLogs); h != nil {
		auditLogger = slog.New(h)
	}
	logAuditExportStatus(cfg, exportLogs != nil)

	// Stage 2: Base Services (RefIDs, Payment, Auditor, Artifacts, Profiles, Remote, Storage)
	globalCatalog := &cfg.Catalog

	refIDs, err := initRefIDs(cfg.RefID, sqlDB)
	if err != nil {
		return nil, err
	}
	auditor := nswaudit.New()
	auditor.RegisterSink(nswaudit.NewLogSink(auditLogger))
	coreAuditor := nswaudit.NewCoreAdapter(auditor)
	var unwiredAudit []string

	paymentService, err := initPayment(cfg.Payment, o, gormDB, refIDs)
	if err != nil {
		return nil, err
	}
	if paymentService != nil && !attachAuditor(paymentService, coreAuditor) {
		unwiredAudit = append(unwiredAudit, "payment")
	}

	artifacts, err := initArtifacts(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := cfg.Flows.CheckWorkflows(ctx, artifacts, globalCatalog); err != nil {
		return nil, err
	}
	stopWarm := warmArtifacts(ctx, artifacts, warmStopTimeout)
	addCleanup(func() error { stopWarm(); return nil })

	companyService := company.NewService(sqlDB)
	userProfileService := user.NewService(sqlDB)

	remoteManager, err := newRemoteManager(tel)
	if err != nil {
		return nil, err
	}
	if err := remoteManager.SetServices(cfg.Services...); err != nil {
		return nil, fmt.Errorf("failed to configure remote services: %w", err)
	}

	internalUploadTypes, err := internalUploadTypesByClient(cfg.Storage, globalCatalog)
	if err != nil {
		return nil, err
	}
	storageStack, err := nswstorage.New(ctx, cfg.Storage, remoteManager, nswstorage.WithInternalUploadTypes(internalUploadTypes))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize storage: %w", err)
	}
	if !attachAuditor(storageStack.Service, coreAuditor) {
		unwiredAudit = append(unwiredAudit, "storage")
	}
	fileAccess, err := newFileAccess(cfg.Storage)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize file tokens: %w", err)
	}

	// Stage 3: Temporal Client
	temporalClient, err := temporal.NewClient(
		cfg.Temporal,
		temporal.WithMetricsHandler(platformmetrics.NewTemporalMetricsHandler(tel.MeterProvider())),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create temporal client: %w", err)
	}
	addCleanup(func() error { temporalClient.Close(); return nil })

	// Stage 4: Task Orchestration Stack
	var parentRunner workflow.TemporalManager
	onTaskCompleted := func(parentWorkflowID, parentStepID string, finalVariables map[string]any) error {
		return parentRunner.CompleteActivation(context.Background(), parentWorkflowID, "", parentStepID, finalVariables)
	}

	var fileTokens tasktypes.FileTokens
	if !cfg.Storage.IsProxy() {
		fileTokens = tasktypes.FileTokens{
			ClientFor: func(serviceID string) (string, bool) {
				clientID, ok := globalCatalog.Clients[serviceID]
				return clientID, ok
			},
			IssueForClient: func(clientID, value string) (string, error) {
				return fileAccess.IssueForClient(clientID, value, fileaccess.ScopeRead)
			},
			RenderConfigOf: tasks.RenderConfigs(artifacts),
		}
	}
	taskObserver, err := platformmetrics.NewWorkflowObserver(tel.MeterProvider(), "task")
	if err != nil {
		return nil, fmt.Errorf("failed to build task workflow metrics observer: %w", err)
	}
	parentObserver, err := platformmetrics.NewWorkflowObserver(tel.MeterProvider(), "workflow")
	if err != nil {
		return nil, fmt.Errorf("failed to build parent workflow metrics observer: %w", err)
	}

	flowRepo := caseflow.NewRepository(sqlDB)
	sharedAttrs := caseflow.SharedAttributes{Repo: flowRepo, Keys: o.sharedCaseAttrKeys}

	task, stopTask, err := initTask(taskInitArgs{
		sqlDB:           sqlDB,
		gormDB:          gormDB,
		temporalClient:  temporalClient,
		remoteManager:   remoteManager,
		paymentService:  paymentService,
		refIDs:          refIDs,
		companyService:  companyService,
		storageService:  storageStack.Service,
		fileTokens:      fileTokens,
		caseAttrs:       sharedAttrs,
		artifacts:       artifacts,
		globalCatalog:   globalCatalog,
		cfg:             cfg,
		opts:            o,
		onTaskCompleted: onTaskCompleted,
		observer:        taskObserver,
	})
	if err != nil {
		return nil, err
	}
	addCleanup(func() error {
		if err := stopTask(); err != nil {
			return fmt.Errorf("failed to stop task worker: %w", err)
		}
		return nil
	})

	tm := task.Manager
	systemTasks := systemcaller.New(tm)
	if paymentService != nil {
		paymentService.SetTaskCompleter(nswpayment.NewTaskCompleter(systemTasks))
	}

	// Stage 5: CaseFlow & Parent Workflow Runner
	flowService := caseflow.NewService(flowRepo, artifacts)
	casesService := cases.NewService(cases.NewCaseRepository(sqlDB), task.Store, artifacts)
	serviceDeps := ServiceDeps{
		SQLDB:       sqlDB,
		Artifacts:   artifacts,
		Catalog:     globalCatalog,
		Flows:       flowService,
		Cases:       casesService,
		Company:     companyService,
		UserProfile: userProfileService,
		TaskStore:   task.Store,
		TaskManager: tm,
		SystemTasks: systemTasks,
		Auditor:     auditor,
	}
	for _, hook := range o.caseFlowHooks {
		if err := hook(serviceDeps); err != nil {
			return nil, fmt.Errorf("host caseflow setup: %w", err)
		}
	}

	pr, stopParentRunner, err := wireParentRunner(temporalClient, cfg.Temporal.Namespace, tm, flowService, parentObserver)
	if err != nil {
		return nil, fmt.Errorf("failed to wire parent runner: %w", err)
	}
	addCleanup(func() error {
		if err := stopParentRunner(); err != nil {
			return fmt.Errorf("failed to stop parent runner: %w", err)
		}
		return nil
	})
	pr.RegisterDefinitionHandler(workflowDefinitionLoader(artifacts))
	parentRunner = pr

	if err := flowService.RegisterWorkflowManager(parentRunner); err != nil {
		return nil, fmt.Errorf("failed to register workflow manager with flow service: %w", err)
	}
	workflowAdmin := workflowadmin.NewHandler(
		workflowadmin.NewService(parentRunner, task.Runner, tm, task.Store),
		workflowadmin.NewCaseService(sqlDB, task.Store, flowService, artifacts),
		auditor,
		cfg.Server.MaxRequestBytes,
	)

	// Stage 6: Authn & Authz
	authnManager, err := nswauthn.NewManager(&authUserProfileAdapter{svc: userProfileService}, cfg.Authn)
	if err != nil {
		return nil, fmt.Errorf("failed to create authn manager: %w", err)
	}
	addCleanup(func() error {
		if err := authnManager.Close(); err != nil {
			return fmt.Errorf("failed to close authn manager: %w", err)
		}
		return nil
	})
	if err := authnManager.Health(); err != nil {
		return nil, fmt.Errorf("authn system health check failed: %w", err)
	}

	routeAuth, err := buildRouteAuth(authnManager, sqlDB)
	if err != nil {
		return nil, err
	}

	// Stage 7: HTTP Routes
	logRequestLimit(cfg.Server)
	taskHandler := buildTaskHandler(cfg, tm, task, artifacts, globalCatalog, fileAccess, userProfileService, auditor)
	fileHandler := newFileHandler(storageStack, fileAccess, auditor)

	handlers := sharedHandlers{
		task:          taskHandler,
		workflowAdmin: workflowAdmin,
		staticData:    staticdata.NewHandler(artifacts),
		profile:       profile.NewHandler(userProfileService, companyService),
		files:         fileHandler,
	}
	if o.mountCompanyRoutes {
		handlers.company = company.NewHandler(companyService)
	}
	if o.mountCompanyWrites {
		handlers.companyWrite = company.NewHandler(companyService,
			company.WithAuditor(auditor), company.WithMaxRequestBytes(cfg.Server.MaxRequestBytes))
	}
	if o.mountPaymentRoutes && paymentService != nil {
		handlers.payment = payment.NewHTTPHandler(paymentService)
	}

	mux := http.NewServeMux()
	checks := append([]healthCheckEntry{
		{name: "database", check: func(ctx context.Context) error { return healthCheckDatabase(ctx, sqlDB) }},
		{name: "authn", check: func(context.Context) error { return authnManager.Health() }},
	}, o.healthChecks...)
	mountHealthRoute(mux, o.serviceName, o.serviceVersion, checks)
	mountSharedRoutes(mux, handlers, routeAuth, o.scopes)

	if o.mountCaseRoutes {
		mountCaseRoutes(mux, casesService, globalCatalog, routeAuth, o.scopes)
	}
	if o.mountClientFlowRoutes {
		if err := mountClientFlowRoutes(mux, flowService, cfg.Flows.Clients, o.clientFlowVarNames, globalCatalog, cfg.Server.MaxRequestBytes, routeAuth, o.scopes); err != nil {
			return nil, err
		}
	}

	routeDeps := RouteDeps{
		ServiceDeps: serviceDeps,
		Mux:         mux,
		Auth:        routeAuth,
	}
	for _, hook := range o.routeHooks {
		if err := hook(routeDeps); err != nil {
			return nil, fmt.Errorf("mount host routes: %w", err)
		}
	}

	if localContent := storageStack.LocalContent; localContent != nil {
		localContent.RegisterRoutes(mux)
	}

	// Stage 8: HTTP Server & Close Hook
	for _, name := range unwiredAudit {
		slog.Warn(name + " audit is not wired: service has no WithAuditor")
	}
	handler := wrapHTTPHandler(tel, o.serviceName, &cfg.CORS, mux, o.skipTraceFunc)
	httpSrv := newHTTPServer(cfg.Server, handler)

	closeFn := func() error {
		var closeErrs []error
		for i := len(o.closers) - 1; i >= 0; i-- {
			if err := o.closers[i](); err != nil {
				closeErrs = append(closeErrs, err)
			}
		}
		for i := len(cleanups) - 1; i >= 0; i-- {
			if err := cleanups[i](); err != nil {
				closeErrs = append(closeErrs, err)
			}
		}
		// Telemetry shuts down last so logs emitted during teardown are exported.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := tel.Shutdown(shutdownCtx); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf("failed to shut down telemetry: %w", err))
		}
		cancel()
		return errors.Join(closeErrs...)
	}

	return &App{Server: httpSrv, close: closeFn}, nil
}

func newRemoteManager(tel *telemetry.Provider) (*remote.Manager, error) {
	mp := tel.MeterProvider()
	var baseWrap func(http.RoundTripper) http.RoundTripper
	if tel != nil {
		baseWrap = tel.Transport
	}
	transportWrap, err := platformmetrics.NewRemoteTransportWrapper(mp, baseWrap)
	if err != nil {
		return nil, fmt.Errorf("failed to build remote transport metrics wrapper: %w", err)
	}
	authErrObs, err := platformmetrics.NewRemoteAuthErrorObserver(mp)
	if err != nil {
		return nil, fmt.Errorf("failed to build remote auth error observer: %w", err)
	}
	return remote.NewManager(
		remote.WithManagerTransportWrapper(transportWrap),
		remote.WithManagerAuthErrorObserver(authErrObs),
	), nil
}

func buildRouteAuth(authnManager *nswauthn.Manager, sqlDB *sql.DB) (RouteAuth, error) {
	taskAuthzGate, err := authzgate.NewMiddleware(caseparty.NewRepository(sqlDB))
	if err != nil {
		return RouteAuth{}, fmt.Errorf("failed to build task authz gate: %w", err)
	}
	authzr, err := authz.New(func(ctx context.Context) (authz.Principal, bool) {
		p, ok := nswauthn.ScopePrincipalFromContext(ctx)
		if !ok {
			return nil, false
		}
		return p, true
	})
	if err != nil {
		return RouteAuth{}, fmt.Errorf("failed to create authz: %w", err)
	}
	return RouteAuth{
		RequireAuth: authnManager.RequireAuthMiddleware(),
		RequireScope: func(scope string) func(http.Handler) http.Handler {
			return authzr.RequireScope(scope)
		},
		TaskAuthz: taskAuthzGate.Handler,
	}, nil
}

func buildTaskHandler(
	cfg *Config,
	tm *orchestrator.TaskManager,
	task *taskStack,
	artifacts *artifact.Set,
	globalCatalog *catalog.Catalog,
	fileAccess *fileaccess.Access,
	userProfileService user.Service,
	auditor nswaudit.Auditor,
) *tasks.HTTPHandler {
	taskFiles := taskFileBinding(cfg.Storage, fileAccess, artifacts)
	canAct := stepCanAct(artifacts, taskauthzext.NewExtension(taskCatalog(globalCatalog)))
	h := tasks.NewHTTPHandler(tm, task.Store, task.Assembler, taskCatalog(globalCatalog), taskFiles, canAct, userDisplayNames{svc: userProfileService}, auditor, cfg.Server.MaxRequestBytes)
	h.TaskTemplateOf = tasks.TaskTemplates(artifacts)
	h.RenderConfigOf = tasks.RenderConfigs(artifacts)
	return h
}

func logStartupSummary(cfg *Config) {
	if cfg.Database.Postgres != nil {
		slog.Info("configuration loaded successfully",
			"db_host", cfg.Database.Postgres.Host,
			"db_port", cfg.Database.Postgres.Port,
			"db_name", cfg.Database.Postgres.Name,
			"db_sslmode", cfg.Database.Postgres.SSLMode,
		)
	}
	slog.Info("CORS configuration",
		"allowed_origins", cfg.CORS.AllowedOrigins,
		"allowed_methods", cfg.CORS.AllowedMethods,
		"allowed_headers", cfg.CORS.AllowedHeaders,
		"allow_credentials", cfg.CORS.AllowCredentials,
		"max_age", cfg.CORS.MaxAge,
	)
	slog.Info("server configuration", "port", cfg.Server.Port)
}

func logRequestLimit(cfg HTTPConfig) {
	if cfg.RequestLimitAboveRecommended() {
		slog.Warn("server.maxRequestBytes is above the recommended limit; each task submission can take several times that much memory",
			"maxRequestBytes", cfg.MaxRequestBytes, "recommended", RecommendedMaxRequestBytes)
	}
}

func newHTTPServer(cfg HTTPConfig, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
}
