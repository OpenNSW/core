# Notifications

Send an **email or SMS** when a workflow step completes — e.g. "applicant submits
an application → confirmation email is sent".

Two things to configure: **where to send** (the host's notification providers)
and **when to send** (an `extensions` block on a step).

## 1. Providers — the `notification.Manager` the host passes in

The extension sends through the `*notification.Manager` it is built with
(`NewNotificationExtension`). The host chooses the providers and their gateway
credentials when it builds the manager: see
[core's notification README](https://github.com/OpenNSW/core/blob/main/notification/README.md).

A host that passes no manager sends nothing: the extension still runs and logs
each notification as skipped. A notification on a channel the manager has no
provider for is logged as failed.

## 2. Sending on a step — the `extensions` block

```json
"extensions": [
  {
    "id": "notification",
    "phase": "POST_RESUME",
    "properties": {
      "channel": "email",
      "subject": "Application received",
      "body": "Your application is now under review."
    }
  }
]
```

| Property      | Required | What it is                                    |
| ------------- | -------- | --------------------------------------------- |
| `channel`     | yes      | `"email"` or `"sms"`.                         |
| `body`        | yes\*    | Message text. SMS uses only this.             |
| `subject`     | email    | Email subject.                                |
| `html_body`   | no       | HTML body, email only (auto-escaped).         |
| `template_id` | no       | Personalised template instead of inline text. |

\* `body`/`subject`/`html_body` may come from `template_id` instead of inline.

**`phase`:** use `POST_RESUME`, which sends in the background. In either phase a
template or send that fails is logged and never stops the step; only invalid
`properties` do. (`PRE_RESUME` sends before the step finishes, so the step waits
on the send.)

## Recipient

The recipient is **not** set on the extension. The completing step's form must
include a field named `notifyRecipient`; its submitted value is used as the
address. The field is optional: if it's missing or empty, nothing is sent and
the workflow continues (logged at `Info` as a skip, not an error).

## Personalised messages — `template_id`

Instead of static `subject`/`body`, point `template_id` at a template document
to weave in data the applicant entered. The document is JSON with up to three
[Go template](https://pkg.go.dev/text/template) fields:

```json
{
  "subject":   "Application received — {{.userform.applicant_name}}",
  "body":      "Dear {{.userform.applicant_name}}, your application is under review.",
  "html_body": "<p>Dear {{.userform.applicant_name}}, your application is under review.</p>"
}
```

- **Data** = accumulated workflow state, namespaced by each step's
  `output_namespace`. With `"output_namespace": "userform"`,
  `{{.userform.applicant_name}}` is the applicant's name.
- **Per field, template wins over the inline fallback.** No `template_id` → the
  inline fields are used directly.
- **A missing variable errors** (`{{.userform.typo}}` fails rather than rendering
  blank) — a broken template is caught, not sent half-empty.
- **`html_body` is auto-escaped**; `subject` and `body` are plain text.

**Register the document** in the artifacts `manifest.json` as a `generic_template`
whose `id` matches `template_id`, then restart the server. The artifact loader
fetches the manifest and templates at startup:

```json
{
  "id": "application-received--notification",
  "kind": "generic_template",
  "loader": "local",
  "path": "application/notification_email.json"
}
```
