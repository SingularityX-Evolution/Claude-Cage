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
| `CAGE_MAIL_TEST_ENTRY` | Set to `1` to expose the isolated test-task entry. Leave unset in production. |
| `CAGE_MAIL_TEST_RECIPIENT` | Test recipient used only by that isolated entry. |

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
  }
}
```

The ordinary task route accepts an account ID, then reads the mailbox from this
file. A caller cannot choose another recipient. The production task source is
therefore the session plus the server-owned assignment.

## Managed task state

`$CAGE_PROFILE/mail-tasks.json` keeps the current task per account so a restart
or a transient disconnect resumes the original Local Mail Watch task ID. The
provider contract is:

- `GET /health`
- `POST /v1/tasks` with `{"recipient":"..."}` and `201`
- `GET /v1/tasks/{id}`

The UI shows `pending`, `mail_received` (`INBOX` or `SPAM`), `expired`, and
`sync_failed`. Tasks are polled every five seconds. Authentication failures and
service outages are shown separately from a task result, and a task that is
still pending after 300 seconds becomes `expired` with the notice
`五分钟内未检测到验证邮件`. Reaching a mail state does not prove a Claude login;
the official client confirms the login result.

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

The local suite covers the service contract, task transitions, restart
persistence, account isolation, `.eml` rendering, sanitization, and link
navigation through an injected opener. A real cross-host run additionally
requires the Mini start-test task, a real sender, and a real copy of the received
message. Those are reported separately; a fixture or a manually displayed window
is not end-to-end success.
