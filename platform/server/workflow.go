// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 Lanka Software Foundation

package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"sync"
	"time"

	"github.com/OpenNSW/core/artifact"
	"github.com/OpenNSW/core/artifact/adapter/generictemplate"
	"github.com/OpenNSW/core/artifact/adapter/htmltemplate"
	"github.com/OpenNSW/core/artifact/adapter/steptemplate"
	"github.com/OpenNSW/core/artifact/adapter/workflowdef"
	"github.com/OpenNSW/core/artifact/loaders"
	"github.com/OpenNSW/core/payment"
	"github.com/OpenNSW/core/refid"
	"github.com/OpenNSW/core/remote"
	sharedaudit "github.com/OpenNSW/core/shared/audit"
	"github.com/OpenNSW/core/staticdata"
	"github.com/OpenNSW/core/taskflow/extensions"
	"github.com/OpenNSW/core/taskflow/orchestrator"
	"github.com/OpenNSW/core/taskflow/plugins"
	"github.com/OpenNSW/core/taskflow/renderer/zoneview"
	"github.com/OpenNSW/core/taskflow/store"
	gormstore "github.com/OpenNSW/core/taskflow/store/gorm"
	"github.com/OpenNSW/core/uiprojector"
	workflow "github.com/OpenNSW/core/workflow"
	"go.temporal.io/sdk/client"
	temporalsdk "go.temporal.io/sdk/temporal"
	"gorm.io/gorm"

	nswauthn "github.com/OpenNSW/core/platform/authn"
	"github.com/OpenNSW/core/platform/catalog"
	"github.com/OpenNSW/core/platform/payloadschema"
	"github.com/OpenNSW/core/platform/profile/company"
	"github.com/OpenNSW/core/platform/profile/user"
	platformrenderer "github.com/OpenNSW/core/platform/renderer"
	nswstorage "github.com/OpenNSW/core/platform/storage"
	"github.com/OpenNSW/core/platform/taskauthz"
	"github.com/OpenNSW/core/platform/tasks"
	taskauthzext "github.com/OpenNSW/core/platform/tasks/extensions/authz"
	"github.com/OpenNSW/core/platform/tasktypes"
)

const (
	parentWorkflowQueue = "INTERPRETER_TASK_QUEUE"
	microWorkflowQueue  = "MICRO_WORKFLOW_QUEUE"
)

type parentTaskActivator interface {
	StartTask(ctx context.Context, payload workflow.TaskPayload) (map[string]any, error)
}

type parentUpstreamService interface {
	CompletionHandler(workflowID string, finalContext map[string]any) error
}

type taskStack struct {
	Manager   *orchestrator.TaskManager
	Runner    workflow.TemporalManager
	Store     *gormstore.TaskStore
	Assembler *zoneview.ZoneViewAssembler
}

func newAdminParkLogger(scope string) func(workflow.AdminParkPayload) error {
	return func(payload workflow.AdminParkPayload) error {
		slog.Error(scope+" parked for admin intervention",
			"workflow_id", payload.WorkflowID,
			"run_id", payload.RunID,
			"case_id", payload.CaseID,
			"node_id", payload.NodeID,
			"node_type", payload.NodeType,
			"task_template_id", payload.TaskTemplateID,
			"manifest_version", payload.ManifestVersion,
			"cause", payload.Cause,
		)
		return nil
	}
}

func wireParentRunner(c client.Client, namespace string, activator parentTaskActivator, upstream parentUpstreamService, observer workflow.LifecycleObserver) (workflow.TemporalManager, func() error, error) {
	if activator == nil {
		return nil, nil, fmt.Errorf("parent task activator cannot be nil")
	}

	onActivation := func(ctx context.Context, payload workflow.TaskPayload) (map[string]any, error) {
		return activator.StartTask(ctx, payload)
	}

	onCompletion := func(_ context.Context, completion workflow.WorkflowCompletion) error {
		log.Printf("\n[Parent Workflow] Completed. Final state: %v\n", completion.FinalVariables)
		if upstream != nil {
			if err := upstream.CompletionHandler(completion.WorkflowID, completion.FinalVariables); err != nil {
				return fmt.Errorf("upstream completion handler: %w", err)
			}
		}
		return nil
	}

	runner := workflow.NewTemporalManager(c, namespace, parentWorkflowQueue, onActivation, onCompletion, workflow.WithLifecycleObserver(observer))
	runner.RegisterAdminParkHandler(newAdminParkLogger("top-level workflow"))
	if err := runner.StartWorker(); err != nil {
		return nil, nil, fmt.Errorf("failed to start parent workflow worker: %w", err)
	}

	stop := func() error {
		runner.StopWorker()
		return nil
	}

	return runner, stop, nil
}

func workflowDefinitionLoader(artifacts *artifact.Set) func(manifestVersion int, templateID string) (workflow.WorkflowDefinition, error) {
	return func(manifestVersion int, templateID string) (workflow.WorkflowDefinition, error) {
		ctx := context.Background()
		reg, err := artifacts.Registry(ctx, manifestVersion)
		if err != nil {
			return workflow.WorkflowDefinition{}, fmt.Errorf("workflow definition %q: %w", templateID, err)
		}
		def, err := workflowdef.Load(ctx, reg, templateID)
		if err == nil {
			return def, nil
		}
		err = fmt.Errorf("workflow definition %q not found in manifest version %d: %w", templateID, manifestVersion, err)
		if errors.Is(err, artifact.ErrNotFound) || errors.Is(err, artifact.ErrInvalid) {
			return workflow.WorkflowDefinition{}, temporalsdk.NewApplicationErrorWithOptions(
				err.Error(), plugins.ErrorTypeConfig, temporalsdk.ApplicationErrorOptions{NonRetryable: true})
		}
		return workflow.WorkflowDefinition{}, err
	}
}

func taskCatalog(c *catalog.Catalog) taskauthz.Catalog {
	return taskauthz.Catalog{Roles: c.Roles, Clients: c.Clients}
}

type authUserProfileAdapter struct {
	svc user.Service
}

func (a *authUserProfileAdapter) GetOrCreateUser(ctx context.Context, p *nswauthn.Principal) (string, error) {
	return a.svc.GetOrCreateUser(ctx, p.IDPUserID, p.Email, p.PhoneNumber, p.OUID, p.OUHandle)
}

type userDisplayNames struct{ svc user.Service }

func (n userDisplayNames) GetDisplayName(ctx context.Context, userID string) (string, error) {
	rec, err := n.svc.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, user.ErrUserNotFound) {
			return "", nil
		}
		return "", err
	}
	return rec.Email, nil
}

func stepNamespace(artifacts *artifact.Set) tasks.NamespaceOf {
	return func(ctx context.Context, record store.TaskRecord) (string, error) {
		reg, err := artifacts.Registry(ctx, record.ManifestVersion)
		if err != nil {
			return "", err
		}
		template, err := steptemplate.Load(ctx, reg, record.ActiveTaskTemplateID)
		if err != nil {
			return "", err
		}
		return template.OutputNamespace, nil
	}
}

func contextStepNamespace(artifacts *artifact.Set) payloadschema.NamespaceOf {
	return func(ctx context.Context, stepTemplateID string) (string, error) {
		version, ok := artifact.ManifestVersionFrom(ctx)
		if !ok {
			return "", fmt.Errorf("step template %q: no artifact manifest version on the context", stepTemplateID)
		}
		reg, err := artifacts.Registry(ctx, version)
		if err != nil {
			return "", err
		}
		template, err := steptemplate.Load(ctx, reg, stepTemplateID)
		if err != nil {
			return "", err
		}
		return template.OutputNamespace, nil
	}
}

func taskManagerOptions() []orchestrator.Option {
	return []orchestrator.Option{orchestrator.WithRequiredPreResumeExtensions(taskauthzext.ExtAuthz)}
}

func stepCanAct(artifacts *artifact.Set, ext *taskauthzext.Extension) tasks.CanAct {
	return func(ctx context.Context, record store.TaskRecord, in taskauthz.Input) (bool, error) {
		if record.ActiveTaskTemplateID == "" {
			return false, nil
		}
		reg, err := artifacts.Registry(ctx, record.ManifestVersion)
		if err != nil {
			return false, fmt.Errorf("step template %q: %w", record.ActiveTaskTemplateID, err)
		}
		template, err := steptemplate.Load(ctx, reg, record.ActiveTaskTemplateID)
		if err != nil {
			return false, fmt.Errorf("step template %q: %w", record.ActiveTaskTemplateID, err)
		}
		return ext.MayActOnStep(ctx, &record, in, template)
	}
}

type registryTemplateProvider struct {
	artifacts *artifact.Set
}

func (p registryTemplateProvider) GetTemplate(ctx context.Context, id string) ([]byte, error) {
	version, ok := artifact.ManifestVersionFrom(ctx)
	if !ok {
		return nil, fmt.Errorf("template %q: no artifact manifest version on the context", id)
	}
	reg, err := p.artifacts.Registry(ctx, version)
	if err != nil {
		return nil, fmt.Errorf("template %q: %w", id, err)
	}
	raw, err := generictemplate.Load(ctx, reg, id)
	if err != nil {
		return nil, fmt.Errorf("template %q not found in manifest version %d: %w", id, version, err)
	}
	return []byte(raw), nil
}

type registryHTMLTemplates struct {
	artifacts *artifact.Set
}

func (p registryHTMLTemplates) HTMLTemplate(ctx context.Context, id string) ([]byte, error) {
	version, ok := artifact.ManifestVersionFrom(ctx)
	if !ok {
		return nil, fmt.Errorf("html template %q: no artifact manifest version on the context", id)
	}
	reg, err := p.artifacts.Registry(ctx, version)
	if err != nil {
		return nil, fmt.Errorf("html template %q: %w", id, err)
	}
	return htmltemplate.Load(ctx, reg, id)
}

type registryStaticData struct {
	artifacts *artifact.Set
}

// Offers reports whether q's value is the const of a row of the static_data
// artifact q's params.id names, as q's manifest version lists it.
func (s registryStaticData) Offers(ctx context.Context, q payloadschema.SearchQuery) (bool, error) {
	id, _ := q.Params["id"].(string)
	if id == "" {
		return false, errors.New(`static data: x-search params name no "id"`)
	}
	_, found, err := s.Title(ctx, q.ManifestVersion, id, q.Value)
	return found, err
}

func (s registryStaticData) Title(ctx context.Context, manifestVersion int, id, value string) (string, bool, error) {
	raw, err := staticdata.LoadAt(ctx, s.artifacts, id, manifestVersion)
	if err != nil {
		return "", false, fmt.Errorf("static data %q in manifest version %d: %w", id, manifestVersion, err)
	}
	row, found, err := staticdata.Find(raw, value)
	if err != nil {
		return "", false, fmt.Errorf("static data %q in manifest version %d: %w: %w", id, manifestVersion, artifact.ErrInvalid, err)
	}
	return row.Title, found, nil
}

// registerGenericTaskTypes registers all built-in generic task plugins.
// The PAYMENT plugin is registered only when paymentService is non-nil.
func registerGenericTaskTypes(
	reg *plugins.Registry,
	mgr *remote.Manager,
	paymentService payment.Service,
	refIDs refid.Registry,
	htmlTemplates tasktypes.HTMLTemplateSource,
	files tasktypes.DocumentSaver,
	staticData tasktypes.StaticData,
	fileTokens tasktypes.FileTokens,
	cases tasktypes.CaseAttributes,
) error {
	entries := []struct {
		taskType string
		plugin   plugins.TaskPlugin
	}{
		{tasktypes.TaskTypeUserInput, plugins.NewUserInputPlugin()},
		{tasktypes.TaskTypeValueWriter, tasktypes.NewValueWriterPlugin()},
		{tasktypes.TaskTypeExternalReview, tasktypes.NewExternalReviewPlugin(mgr, fileTokens, cases)},
		{tasktypes.TaskTypeAuthAPICall, tasktypes.NewAPICallPlugin(mgr)},
		{tasktypes.TaskTypeRefIDGenerator, tasktypes.NewRefIDGeneratorPlugin(refIDs)},
		{tasktypes.TaskTypeHTMLDocumentGenerator, tasktypes.NewHTMLDocumentGeneratorPlugin(htmlTemplates, files, staticData)},
		{tasktypes.TaskTypeRemoteFileArchiver, tasktypes.NewRemoteFileArchiverPlugin(mgr, files)},
	}
	if paymentService != nil {
		entries = append(entries, struct {
			taskType string
			plugin   plugins.TaskPlugin
		}{tasktypes.TaskTypePayment, tasktypes.NewPaymentPlugin(paymentService)})
	}

	for _, e := range entries {
		if err := reg.Register(e.taskType, e.plugin); err != nil {
			return fmt.Errorf("failed to register %s plugin: %w", e.taskType, err)
		}
	}
	return nil
}

func attachAuditor(svc any, auditor sharedaudit.Auditor) bool {
	setter, ok := svc.(interface {
		WithAuditor(a sharedaudit.Auditor)
	})
	if !ok {
		return false
	}
	setter.WithAuditor(auditor)
	return true
}

func buildSearchValidators(deps PluginDeps, hooks []func(PluginDeps) payloadschema.SearchValidators) payloadschema.SearchValidators {
	validators := payloadschema.SearchValidators{
		"static-data": registryStaticData{artifacts: deps.Artifacts},
	}
	for _, hook := range hooks {
		for service, v := range hook(deps) {
			validators[service] = v
		}
	}
	return validators
}

type taskInitArgs struct {
	sqlDB           *sql.DB
	gormDB          *gorm.DB
	temporalClient  client.Client
	remoteManager   *remote.Manager
	paymentService  payment.Service
	refIDs          refid.Registry
	companyService  company.Service
	storageService  nswstorage.Service
	fileTokens      tasktypes.FileTokens
	caseAttrs       tasktypes.CaseAttributes
	artifacts       *artifact.Set
	globalCatalog   *catalog.Catalog
	cfg             *Config
	opts            buildOptions
	onTaskCompleted orchestrator.TaskCompletedCallback
	observer        workflow.LifecycleObserver
}

func initTask(args taskInitArgs) (*taskStack, func() error, error) {
	pluginsRegistry := plugins.NewRegistry()
	if err := registerGenericTaskTypes(
		pluginsRegistry,
		args.remoteManager,
		args.paymentService,
		args.refIDs,
		registryHTMLTemplates{artifacts: args.artifacts},
		args.storageService,
		registryStaticData{artifacts: args.artifacts},
		args.fileTokens,
		args.caseAttrs,
	); err != nil {
		return nil, nil, err
	}

	taskStore := gormstore.New(args.gormDB)
	pluginDeps := PluginDeps{
		SQLDB:     args.sqlDB,
		Remote:    args.remoteManager,
		Storage:   args.storageService,
		Company:   args.companyService,
		RefIDs:    args.refIDs,
		Artifacts: args.artifacts,
		TaskStore: taskStore,
		Catalog:   args.globalCatalog,
	}
	for _, hook := range args.opts.taskPluginHooks {
		if err := hook(pluginDeps, pluginsRegistry); err != nil {
			return nil, nil, fmt.Errorf("register host task plugins: %w", err)
		}
	}

	projectors := append(uiprojector.DefaultProjectors(), platformrenderer.NewPaymentProjector())
	projectors = append(projectors, args.opts.uiProjectors...)
	uiAssembler, err := uiprojector.NewAssembler(registryTemplateProvider{artifacts: args.artifacts}, projectors)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build ui assembler: %w", err)
	}
	taskRenderer := zoneview.NewTaskRenderer(uiAssembler)
	zoneAssembler := zoneview.NewZoneViewAssembler(taskRenderer, args.artifacts)

	var tm *orchestrator.TaskManager

	microActivationHandler := func(ctx context.Context, payload workflow.TaskPayload) (map[string]any, error) {
		log.Printf("\n[Micro Workflow] Step activated: node=%s template=%s\n", payload.NodeID, payload.TaskTemplateID)
		if tm == nil {
			return nil, fmt.Errorf("task manager is not initialized (misconfiguration)")
		}
		return tm.StartTaskStep(ctx, payload)
	}

	microCompletionHandler := func(ctx context.Context, completion workflow.WorkflowCompletion) error {
		log.Printf("\n[Micro Workflow] Completed. Final state: %v\n", completion.FinalVariables)
		if tm == nil {
			return fmt.Errorf("task manager is not initialized (misconfiguration)")
		}
		return tm.HandleTaskCompletion(ctx, completion)
	}

	workflowRunner := workflow.NewTemporalManager(args.temporalClient, args.cfg.Temporal.Namespace, microWorkflowQueue, microActivationHandler, microCompletionHandler, workflow.WithLifecycleObserver(args.observer))
	logTaskPark := newAdminParkLogger("task workflow")
	workflowRunner.RegisterAdminParkHandler(func(payload workflow.AdminParkPayload) error {
		_ = logTaskPark(payload)
		if tm == nil {
			return fmt.Errorf("task manager is not initialized (misconfiguration)")
		}
		return tm.HoldTask(context.Background(), payload)
	})

	extensionsRegistry := extensions.NewRegistry()
	if err := registerNotify(extensionsRegistry, args.cfg.Notification, registryTemplateProvider{artifacts: args.artifacts}); err != nil {
		return nil, nil, err
	}
	if err := taskauthzext.Register(extensionsRegistry, taskCatalog(args.globalCatalog)); err != nil {
		return nil, nil, fmt.Errorf("register authz extension: %w", err)
	}
	if err := payloadschema.Register(
		extensionsRegistry,
		registryTemplateProvider{artifacts: args.artifacts}.GetTemplate,
		contextStepNamespace(args.artifacts),
		buildSearchValidators(pluginDeps, args.opts.searchValidatorHooks),
	); err != nil {
		return nil, nil, fmt.Errorf("register payload schema extension: %w", err)
	}
	tm = orchestrator.NewTaskManager(taskStore, args.artifacts, pluginsRegistry, extensionsRegistry, workflowRunner, args.onTaskCompleted, taskRenderer, taskManagerOptions()...)

	if err := workflowRunner.StartWorker(); err != nil {
		return nil, nil, fmt.Errorf("failed to start micro workflow worker: %w", err)
	}

	stop := func() error {
		workflowRunner.StopWorker()
		return nil
	}

	return &taskStack{
		Manager:   tm,
		Runner:    workflowRunner,
		Store:     taskStore,
		Assembler: zoneAssembler,
	}, stop, nil
}

func initArtifacts(ctx context.Context, cfg *Config) (*artifact.Set, error) {
	artifactLoader, err := loaders.New(ctx, cfg.ArtifactLoader)
	if err != nil {
		return nil, fmt.Errorf("failed to create artifact loader: %w", err)
	}

	opts := []artifact.SetOption{artifact.WithPinnedVersion(cfg.Artifacts.ManifestVersion)}
	if cfg.Artifacts.FileCacheBytes != 0 {
		opts = append(opts, artifact.WithFileCacheBytes(cfg.Artifacts.FileCacheBytes))
	}
	artifacts, err := artifact.LoadSet(ctx, artifactLoader, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load artifact manifests: %w", err)
	}
	return artifacts, nil
}

func warmArtifacts(ctx context.Context, artifacts *artifact.Set, stopTimeout time.Duration) (stop func()) {
	warmCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	version := artifacts.Current()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := artifacts.Warm(warmCtx, version); err != nil {
			slog.Warn("failed to warm the artifact file cache", "version", version, "error", err)
		}
	}()
	return sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(stopTimeout):
			slog.Warn("artifact file cache warm-up did not stop in time; continuing without it", "version", version, "timeout", stopTimeout)
		}
	})
}
