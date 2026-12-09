# Local Mail Watch pilot

This is the Cage side of the ordinary-mail cross-host pilot. It is testable
without a real mailbox: the Go tests use a fake Local Mail Watch service and a
clearly labelled `test-*.eml` copy, while the Mac mini keeps the separate Local
Mail Watch service.

## Trusted server configuration

Only the Cage workbench process on the trusted host reads these variables. They
are not compiled into the desktop app, not sent to the renderer, and not read by
the browser.

| Variable | Meaning |
| --- | --- |
| `LOCAL_MAIL_WATCH_BASE_URL` | Current administrator-configured service origin. HTTPS is required; plain HTTP is accepted only for loopback tests. |
| `LOCAL_MAIL_WATCH_TOKEN` | Service-to-service bearer token. |
| `CAGE_MAIL_TEST_ENTRY` | Set to `1` to expose the isolated test-task binding entry. Leave unset in production. |

Changing the temporary tunnel hostname or the token is a configuration change
followed by a workbench restart. A request never follows a redirect, so the
bearer token stays on the configured origin.

## Server-owned mailbox mapping

`$CAGE_PROFILE/mail-identities.json` maps an existing Cage Claude account ID to
the mailbox assigned to it. The administrator writes this file; no HTTP route
writes it. The UI only shows the assigned mailbox for that account.

```json
{
  "version": 1,
  "accounts": {
    "000000000000000000000000": "recipient@example.com"
  },
  "test_accounts": [
    "111111111111111111111111"
  ]
}
```

The ordinary task route accepts an account ID, then reads the mailbox from this
file. A caller cannot choose another recipient. The production task source is
therefore the session plus the server-owned assignment. `test_accounts` is a
server-side designation: those accounts are refused by the production task
route, and the isolated test entry accepts only an account listed there and
whose mailbox is also present in `accounts`. Public input never grants an
account permission.

## Managed task state

`$CAGE_PROFILE/mail-tasks.json` keeps the current task per account so a restart
or a transient disconnect resumes the original Local Mail Watch task ID. The
provider contract is:

- `GET /health`
- `POST /v1/tasks` with `{"recipient":"..."}` and `201`
- `GET /v1/tasks/{id}`

The UI shows `pending`, `mail_received` (`INBOX` or `SPAM`), `expired`, and
`sync_failed`. Tasks are polled every five seconds. Only `pending` tasks are
polled; `mail_received`, `expired`, and `sync_failed` are terminal results and
stop the watch while retaining the ID.

The service is authoritative for the terminal state. If the five-minute
countdown ends while the service still reports `pending`, Cage keeps the task
and keeps querying the same ID; the UI shows that the countdown ended and the
state is pending confirmation. A transport, authentication, or rejected-request
error is not a `sync_failed` result: Cage keeps the original ID, records a
visible error kind, and retries. `sync_failed` is accepted only from a successful
service response. `expired` and its `五分钟内未检测到验证邮件` notice likewise
come only from the service. Reaching a mail state does not prove a Claude login;
the official client confirms the login result.

## Isolated test-task binding

The test entry does not call `POST /v1/tasks`. A trusted operator creates the
task with the Mini-side local `start-test`, then posts the known ID to:

```
POST /api/mail/test-tasks
{"account_id":"<server-designated test account>","task_id":"<mini start-test id>"}
```

Cage performs `GET /v1/tasks/{id}`, requires the returned ID to equal the
requested ID, and requires the returned recipient to equal that account's
server-assigned mailbox. Only then does it bind and persist the task; subsequent
polls use the same GET path and ID. A mismatch, an unlisted account, or a
production task already active for that account is rejected.

## Authorized message copies

The service exposes Gmail metadata only. Cage never pulls message bodies from a
central Gmail account and never forwards verification codes, login links, or
sessions. To display a message the employee already may read, place its ordinary
`.eml` copy at:

```
$CAGE_PROFILE/mail/messages/<account-id>/<message-id>.eml
```

The copy is parsed on the trusted host: headers are reduced to sender,
recipients, time and subject; HTML is sanitized; scripts, styles, images, forms
and active URL schemes are dropped. Only `http`/`https` links without credentials
are kept. Clicking one opens it through the existing account-browser path in the
Debian account Chromium profile. Files named `test-*.eml` are marked as test
copies in the UI.

## Verification levels

The local suite covers the service contract, known-ID binding through GET,
production/test account separation, task transitions, service-authoritative
terminal states, countdown-ended/pending-confirmation behavior, restart
persistence, account isolation, `.eml` rendering, sanitization, and link
navigation through an injected opener. A real cross-host run additionally
requires the Mini start-test task, a real sender, and a real copy of the received
message. Those are reported separately; a fixture, a local fake service, or a
manually displayed window is not end-to-end success.
