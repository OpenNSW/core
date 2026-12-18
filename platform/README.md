# platform

The application layer of a single window, built on core's libraries. A single window takes these packages as a set:
they share one principal (`authn`), one catalog of roles and clients (`catalog`) and one audit trail (`audit`), and
they wire HTTP routes and middleware.

## What belongs here

A package belongs in `platform` when it needs the platform's shared types or the server's shape: it imports
`platform/authn`, `platform/catalog` or `platform/audit`, or it registers routes or middleware.

A package that works without adopting those conventions is a library and gets its own module at the top of the
repository, or joins an existing one. Examples are `storage` (drivers and the upload service), `htmlgen` (HTML
rendering) and `refid` (reference numbers). A library never imports `platform`; `platform` imports libraries.

`platform/storage` and the top-level `storage` module show the split. The `storage` library stores files and
presigns URLs for any caller. `platform/storage` picks a backend from the `storage` library or a proxy onto another
service, serves files over HTTP, and issues file tokens whose holder is an `authn` principal.

## Packages

| Package | What it does |
|---|---|
| `authn` | The application's boundary onto `core/authn`: the principal of an authenticated request |
| `catalog` | Maps the logical names used in configuration onto a deployment's IdP roles and OAuth2 client IDs |
| `audit` | Structured audit events for security-relevant actions |
| `securitylog` | Security events worth alerting on |
| `systemlog` | A log line for every inbound HTTP request |
| [`storage`](storage/README.md) | Serves a deployment's files from a `storage` library backend or a proxy onto another service |
| [`storage/filetoken`](storage/filetoken/README.md) | Seals a grant (resource, holder, scopes) into an opaque encrypted token, and opens it |
| [`storage/fileaccess`](storage/fileaccess/README.md) | Decides who a file token is for, what it allows and how long it lasts |
| [`payloadschema`](payloadschema/README.md) | Checks step submissions against their JSON Schema |
| [`taskauthz`](taskauthz/README.md) | The shared vocabulary of task authorization |
| [`tasktypes`](tasktypes/README.md) | The generic task types a workflow step names, such as `AUTH_API_CALL`, `EXTERNAL_REVIEW` and `PAYMENT` |
| [`payment`](payment/README.md) | Connects `core/payment` to the task engine and to `refid` |
| [`filefields`](filefields/README.md) | Reads and rewrites the file fields a task's render config declares |
| [`renderer`](renderer/README.md) | UI projectors for the platform's task types, such as the payment instructions |
| `caseflow` | Creates a long-lived case, and starts and records its workflows (flows), including flows another system starts over HTTP |
| `caseparty` | Records which organizational unit holds which role on a case |
| `tasks` | The HTTP handlers of the `core/taskflow` task engine: reading, claiming, saving a draft of and completing a task step |
| `tasks/readauthz` | Decides whether a caller may read a task, and the claims that shape what they see in it |
| `tasks/authzgate` | Middleware on the task routes that attaches the caller's identity and a lookup of the roles they own the task's case in, for `tasks/readauthz` and `tasks/extensions/authz` |
| [`tasks/extensions/authz`](tasks/extensions/authz/README.md) | A task extension that decides whether the caller may run a command on a task at its current state |
| [`tasks/extensions/notify`](tasks/extensions/notify/README.md) | A task extension that sends an email or SMS when a workflow step completes |
| `tasks/systemcaller` | Completes task steps as the system principal, for code in the service itself |
| `workflowadmin` | The admin view of a deployment's workflows: a workflow's engine state, and resolving or force-parking a step |
| `cases` | A caller's view of the cases their organizational unit owns, searchable and filtered by state or a host-defined type, and of the tasks on them for the roles their unit holds there |
| `profile` | HTTP handler for the authenticated caller's own profile and nested company summary |
| `profile/company` | Company profiles: a company's name, organizational unit handle, roles and data, and the HTTP handler that lists companies |
| `profile/user` | User profiles: the record a user gets on first sign-in, keyed by their identity provider ID and kept in step with the email, phone and organizational unit in their token |
| [`server`](server/README.md) | Shared HTTP server and bootstrap wiring for OpenNSW platform deployments, with extension hooks for host-specific plugins, projectors, caseflow callbacks, and routes |
