# platform/server

Shared HTTP server and bootstrap wiring for OpenNSW platform deployments.

`server.Build` initializes the platform subsystems in dependency order—logging,
OpenTelemetry (`core/telemetry`), Postgres, reference IDs, payments, artifacts,
profiles, remote services, storage, Temporal workers, `caseflow`, `workflowadmin`,
`authn`, `authz`, and built-in HTTP routes—and exposes functional options for a
host to plug in its own task plugins, UI projectors, caseflow callbacks, extra
routes, health checks, and cleanup hooks.

## Usage

### Standalone case-processing service

```go
cfg, err := loadConfig()
app, err := server.Build(ctx, &cfg,
    server.WithServiceInfo("case-api", version),
    server.WithCaseRoutes(),
    server.WithClientFlowRoutes(clientFlowVarNames),
)
if err != nil {
    os.Exit(1)
}
defer app.Close()
```

### Full single window with host extensions

```go
app, err := server.Build(ctx, &cfg.Config,
    server.WithServiceInfo("my-nsw-api", version),
    server.WithScopes(myScopes),
    server.WithPaymentGateways(map[string]payment.Factory{"gw": newGateway}),
    server.WithPaymentRoutes(),
    server.WithCompanyRoutes(),
    server.WithSharedCaseAttributes(sharedAttrKeys),
    server.WithTaskPlugins(registerHostPlugins),
    server.WithUIProjectors(myProjector),
    server.WithCaseFlowSetup(initDomainServices),
    server.WithRoutes(mountHostRoutes),
)
```

## Extension Points

- **`WithTaskPlugins`**: runs before `MICRO_WORKFLOW_QUEUE` starts, receiving
  `PluginDeps` (`SQLDB`, `Remote`, `Storage`, `Company`, `RefIDs`, `Artifacts`,
  `TaskStore`, `Catalog`).
- **`WithUIProjectors`**: appends host UI projectors after the platform's
  defaults (`uiprojector.DefaultProjectors()` and `renderer.NewPaymentProjector()`).
- **`WithSearchValidators`**: registers host `x-search` validators with
  `platform/payloadschema` for form submission validation.
- **`WithCaseFlowSetup`**: runs after `TaskManager` is built and before
  `INTERPRETER_TASK_QUEUE` starts, so domain services can register completion
  callbacks on `ServiceDeps.Flows` (and share `ServiceDeps.Cases`) before any
  workflow completes.
- **`WithRoutes`**: mounts host HTTP routes on `RouteDeps.Mux` using
  `RouteDeps.Auth` (`Require`, `RequireAuth`, `RequireScope`, `TaskAuthz`).
- **`WithCloser`**: registers host cleanup hooks run in LIFO order before
  platform resources shut down (with telemetry always flushed last).
