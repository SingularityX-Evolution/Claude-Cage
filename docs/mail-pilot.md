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
| `LOCAL_MAIL_WATCH_BASE_URL` | SSO requires the configured private Tailcat service origin. |
| `LOCAL_MAIL_WATCH_TOKEN` | Service-to-service bearer token. |
| `CAGE_MAIL_TEST_ENTRY` | Set to `1` to expose the isolated test-task binding entry. Leave unset in production. |

The pilot uses the [host-native Tailcat private channel](mail-watch-channel.md)
(`http://mailwatch.mini.tailcat`, mapped directly to Mac mini `18746` over
userspace WireGuard with no TUN or `/etc/hosts`). Changing the endpoint or
credential requires a workbench restart. A request never follows a redirect, so
the bearer token stays on the configured origin.

## SSO activation and mail access

Coordinate the [SSO migration](sso-casdoor.md) with the control plane.
A verified employee session resolves its email over Tailcat using a separate
`binding-resolver.key` proof. The resolve endpoint checks the subject header,
timestamp, nonce and HMAC. It issues a 30-second grant bound to the subject,
recipient and binding revision. Reads require the service bearer,
`X-Cage-SSO-Email` and `X-Cage-Binding-Grant`. The service rechecks the enabled
binding before returning long-poll results. Keep the resolver key on the
trusted host and control plane only.

## Legacy local mailbox mapping (no SSO authorization)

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

## Continuous backfill and realtime cursor sync

Instead of requiring operators or employees to manually start a 5-minute
watch task before requesting a login email, `LocalMailWatch` and Cage run a
continuous, strictly scoped backfill + `historyId` incremental sync pipeline:

### Mac mini `LocalMailWatch` security boundary & sync contract

1. **Delivery metadata**. The deployed sync worker uses enabled central
   bindings. It checks Gmail metadata before requesting raw mail, rejecting
   aggregator aliases, mixed recipients and missing or conflicting delivery
   headers. Verify that the forwarding setup preserves an unambiguous managed
   recipient in `To` and `Delivered-To` or `X-Original-To`.
2. **Idempotent SQLite index & `0600` originals**: Verified managed messages
   are written atomically as `0600` `<sha256>.eml` files under `originals/` and
   indexed in `synced_messages` (`seq` monotonic cursor, `gmail_message_id`
   `UNIQUE` for idempotent `INSERT OR IGNORE`).
3. **Initial backfill + `historyId` incremental loop + `404` recovery**: On
   first start (or when the managed allowlist fingerprint expands),
   `LocalMailWatch` captures the current Gmail `historyId`, runs targeted
   managed-recipient `messages.list` through the final page, persists the
   baseline, then polls
   `users.history.list(startHistoryId=..., historyTypes=['messageAdded'])`. If
   Gmail returns `404` (expired `historyId`), it automatically runs an
   idempotent recovery backfill and resets the cursor.
4. **Per-recipient API** (bearer, subject and grant required):
   - `GET /v1/mailbox/events?recipient=<addr>&after_seq=<seq>&limit=<n>[&wait_ms=<ms>]`
     — requires a single managed `recipient` (`400`/`403` otherwise; no global
     mailbox listing endpoint exists). Supports optional short long-poll
     wakeup (`wait_ms`) for sub-second arrival notification.
   - `GET /v1/mailbox/messages/<sha256-or-seq>/original?recipient=<addr>` —
     verifies recipient ownership, SHA-256 integrity, and single-recipient `To`
     header before returning `200 message/rfc822` with `X-Cage-Original-*`
     headers.
   - `GET /health` reports only coarse status (`service`, `gmail`, `sync`) and
     never discloses aggregator or managed email addresses or tokens.
   - Legacy `/v1/tasks*` routes require explicit `LOCAL_MAIL_WATCH_TEST_ENTRY=1` on the service. Leave this disabled in production.

### Cage automatic background inbox sync

- Under SSO, synchronization starts only after verified central activation.
  Each mailbox partition uses the SHA-256 of the normalized recipient.
  Cursors live at `$CAGE_PROFILE/mail/cursors/<partition>/<account-id>.json`.
- Every downloaded original is re-validated (SHA-256, MIME, single-recipient
  `To`) and stored atomically as `0600`
  `$CAGE_PROFILE/mail/messages/<partition>/<account-id>/<sha256>.eml`.
- Transient failures use exponential backoff without advancing the cursor;
  restarts resume cleanly from the persisted `last_seq`.
- Under SSO, `GET /api/mail`, `POST /api/mail/accounts/{id}/sync`,
  `GET /api/mail/accounts/{id}/messages/{message}`, and
  `POST /api/mail/accounts/{id}/messages/{message}/open-link` enforce strict
  employee scoping (`401` unauthenticated, `403` unassigned/cross-employee or
  disabled test account).
- The 「用户消息」 tab opens directly into the live synced inbox without any
  manual 5-minute watch button, renders sanitized HTML/text originals, and
  opens official `https://claude.ai/magic-link#...` sign-in links in the
  account's built-in Cage browser tab via `/mail-open` while redacting
  fragments from tabs, events, history, and logs.

## Managed task state (legacy compatibility)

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

## Isolated test-task creation

The test entry never calls the production `POST /v1/tasks` route. It calls the
Mini service's isolated test endpoint:

```
POST /v1/test-tasks
{"recipient":"<server-assigned test mailbox>"}
```

Mini reuses its local `start-test`, selects its configured fixed test sender and
allowed recipient, and returns `201` with the same task structure as a normal
task. Cage takes the account ID from the server-side test mapping, calls the
test endpoint, validates the returned ID and recipient, persists the task, and
polls `GET /v1/tasks/{id}` every five seconds. The UI starts this with one
button; no task ID has to be entered.

If Mini has not deployed the endpoint, Cage reports that the test creation
endpoint is missing and does not fall back to a production task. The older
known-ID binding remains available as an explicit compatibility field
(`task_id`) but the UI no longer requires it. A non-test account, a recipient
outside the server mapping, or an active task of the other kind is rejected.

## Managed message copies

A received, task-matched original is fetched automatically as described below
and stored at:

```
$CAGE_PROFILE/mail/messages/<partition>/<account-id>/<sha256>.eml
```

An operator may still place an ordinary copy manually; the store accepts it the
same way. The copy is parsed on the trusted host: headers are reduced to sender,
recipients, time and subject; HTML is sanitized; scripts, styles, images, forms
and active URL schemes are dropped. Only `http`/`https` links without credentials
are kept. Clicking one opens it through the existing account-browser path in the
Debian account Chromium profile. Files named `test-*.eml` are marked as test
copies in the UI and are never removed by sync.

## Verification levels

The local suite covers the service contract, test-task creation through
`POST /v1/test-tasks`, create-then-poll, missing-endpoint rejection without a
formal-task fallback, known-ID binding compatibility, production/test account
separation, task transitions, service-authoritative terminal states,
countdown-ended/pending-confirmation behavior, restart persistence, account
isolation, `.eml` rendering, sanitization, and link navigation through an
injected opener. A real cross-host run additionally requires the deployed Mini
test endpoint, a real sender, and a real copy of the received message. Those are
reported separately; a fixture, a local fake service, or a manually displayed
window is not end-to-end success.

## Trusted original body

The Mini service adds one task-scoped route; the existing `/v1/tasks` and
`/v1/test-tasks` shapes are unchanged:

```
GET /v1/tasks/{task-id}/original
Authorization: Bearer <local service token>
```

Mini returns `200 message/rfc822` only for a task it already matched to exactly
one Gmail message (`mail_received`, with the matched Gmail message ID stored
internally). The response carries `X-Cage-Original-Sha256`,
`X-Cage-Original-Recipient`, `X-Cage-Original-Folder`, and
`X-Cage-Original-Size`. There is no Gmail list, search, or arbitrary mailbox
route: the path is derived from a task ID Cage created, the lookup key is that
task's stored matched message ID, and the decoded RFC 5322 bytes must still be
addressed to exactly the task recipient before anything is returned.

| Result | Meaning |
| --- | --- |
| `401` | Missing or wrong service bearer token. |
| `403` | The Gmail credential cannot read the original (`gmail.readonly` missing), or the message recipient does not match the task. |
| `404` | No such task. |
| `409` | The task has not received a mail, or it has no matched original (for example an older task created before this field existed). |
| `413` | The original exceeds the 10 MiB limit. |
| `503` | Gmail is temporarily unavailable; safe to retry later. |

Mini caps the raw message at 10 MiB and the Gmail JSON response at the matching
base64 envelope size. It never logs the bearer token, OAuth token, client
secret, raw headers, or message bytes.

## Automatic body sync

After the five-second poll adopts `mail_received`, Cage calls the task-scoped
route with its own bearer token, using the configured origin only, no redirects,
a bounded timeout, and a 10 MiB response cap. Before writing anything it
re-checks:

- `X-Cage-Original-Recipient` equals the server-owned mailbox for this account;
- `X-Cage-Original-Folder` equals the arrived folder;
- the recomputed SHA-256 equals `X-Cage-Original-Sha256`;
- the raw message parses as MIME and its `To` is exactly the account mailbox.

The verified bytes are stored atomically at
`mail/messages/<account-id>/<sha256>.eml` with mode `0600`. The SHA-256 makes
repeat polls and duplicate deliveries idempotent. A failed sync never downgrades
`mail_received`: the task keeps its arrival state and the UI shows a separate
original-sync notice.

Transient failures (`503`, `404`, `409`) retry with exponential backoff capped
at five minutes and stop after eight attempts. Permanent failures (`401`,
`403`, scope not upgraded, oversized, MIME/recipient mismatch) stop automatic
retries and expose a manual `POST /api/mail/accounts/{id}/sync` retry. The URL,
token, raw headers, and identity file remain server-only and are never included
in state responses.

`gmail.readonly` is the minimum scope for `format=raw`:
`https://www.googleapis.com/auth/gmail.readonly`. A new consent is required
once; after that the same service token and task route are used unchanged.

## Real cross-host verification (2026-12-11)

After the Mini service was granted `gmail.readonly`, the pilot passed these real
checks with no manual `.eml` export or import:

- Existing pre-consent task `qpawbmECKxPy6i698PBXO6PR-NO_dGtd` (subject
  `Cage 自动正文同步验收 2026-12-11 16:26`) was resynced from the UI and stored
  as `b545f596...eml` with mode `0600` and a matching SHA-256.
- A new Cage test task `iAXbohY3PCUEbPd9zoqnklTLlGxfb5Bm` received exactly one
  new email (subject `Cage 全自动正文同步验收 2026-12-11 17:55`, link
  `https://example.com/cage-pilot/AUTO-SYNC-20261211-1755`). Cage reached
  `mail_received/INBOX` at 17:55:15 and stored the original automatically at
  17:55:23 as `7743146b...eml`, `0600`, SHA-256
  `7743146bd4e59ddb2bd23462bd4f39b766f74d7948f9734a037ca6db765b0e9e`, without
  clicking the retry button.
- Clicking the new message's only link opened it in the Pilot account Debian
  Chromium; the window title was `Example Domain - Chromium` and the address bar
  URL was exactly `https://example.com/cage-pilot/AUTO-SYNC-20261211-1755`.
- The Mini original route still rejected an unauthenticated request with `401`
  and an unknown task with `404`; `/api/mail` state contained no service URL,
  bearer token, raw headers or identity file. The labelled
  `test-cage-pilot.eml` sample remained present and marked as a test copy.

Evidence JSON and UI screenshots are stored locally under
`~/.cage-mail-pilot/evidence/` and are not part of the repository.
