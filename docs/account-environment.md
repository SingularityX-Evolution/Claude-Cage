# Managed account environments

A managed Claude account has a pinned timezone, language and network selection. The account card and employee workbench show these values. The proxy label describes the selected route. Launch checks determine whether that route is usable.

## Team defaults

Set these variables on the Cage server before starting it. Configure the node through Cage’s existing Clash import and apply flow. Account policies reference its opaque ID.

| Server variable | Value | Default |
| --- | --- | --- |
| `CAGE_TEAM_TIMEZONE` | IANA timezone name, for example `Asia/Tokyo` or `UTC` | Current node region or VM timezone |
| `CAGE_TEAM_LANGUAGE` | Canonical browser language tag, for example `ja-JP`, `fr-CA` or `zh-Hant-TW` | Current node region or VM browser language |
| `CAGE_TEAM_PROXY_NODE_ID` | Existing 24-character lowercase hexadecimal node ID | No account-specific proxy. Follow the VM’s environment route |
| `CAGE_TEAM_REQUIRE_PROXY` | `1` to require an account node, `0` otherwise | `0` |

Explicit team timezone and language take precedence over regional suggestions. On an unconfigured VM, the region defaults are Etc/UTC and en-US. The server checks the timezone against IANA zones and backward links and the installed timezone data. Language tags use the guest launcher's two- or three-letter language and optional subtags. Use the browser tag in policy. Cage preserves the supplied IANA name. Numeric regions such as es-419 use en_US.UTF-8 for glibc while retaining the requested browser language.

Cage snapshots the resolved values in its private account registry when it creates an account or login draft. Older managed accounts keep their existing route, including dedicated desktop networks. Until an explicit policy edit or login admission pins their settings, Cage resolves their timezone and language in memory for display and launch. A catalog read or rename leaves stored environment metadata untouched. Pinned accounts keep their selections across restarts. A missing or unavailable selected node keeps external traffic closed. Required nodes also need a successful gate readiness check before launch.

An operator can also replace team defaults with `POST /api/team-environment`. Send a JSON object with `timezone`, `language`, `require_proxy` and `proxy_node_id`. The saved team policy takes precedence over server variables. Read it using `GET /api/team-environment`. Both routes require an operator.

## Account overrides

Open Settings on the managed account card to edit its timezone, language or selected node. The API also supports changing the strict proxy requirement. Stop the affected account's browser, desktop, terminals and CLI tasks before changing its environment. An operator can submit a partial update with `POST /api/claude-accounts`.

```json
{
  "action": "update",
  "id": "<managed account ID>",
  "environment": {
    "timezone": "Europe/Paris",
    "language": "fr-FR",
    "require_proxy": true
  },
  "proxy_node_id": "<existing managed node ID>"
}
```

Omitted fields keep their pinned values. To resume the VM route, set `require_proxy` to false and `proxy_node_id` to an empty string in the same request. Connection strings, subscription URLs and credentials belong in the proxy manager.

## Launch and access

- A numbered Debian desktop runs in its own guest home. The account browser, including mail links, uses its own Chromium user-data directory, language flag and Accept-Language preferences. Selected nodes use Cage's network namespace and egress gate. The login PTY receives account-specific timezone and language exports. Localhost, IPv4 loopback and IPv6 loopback are excluded from application proxying.
- The shared sign-in browser sends the account’s Accept-Language header on the login tab. JavaScript timezone and locale on that tab come from the shared Chromium process.
- These settings are passed to guest processes. The Go server and its Casdoor and Mail Watch clients keep their process environment.
- With SSO enabled, the employee may read `GET /api/claude-accounts/{id}/environment` for an assigned account. The response contains `timezone`, `language` and `proxy_mode` (`environment`, `dedicated` or `node`). Other accounts and policy mutations return 403. The local identity mapping grants the admin role. With SSO disabled, the authenticated local operator can update accounts.
- Only the server operator can change startup variables. The team policy API uses the same local admin boundary as per-account edits.

## Troubleshooting

If a required launch fails, check that the node still exists, reapply its Clash configuration, and check the egress gate. Use the existing account browser to inspect the route after it opens. For a language change on an upgraded guest, sync guest components and restart the affected session. The Debian setup installs the glibc locale catalog. An older guest missing a locale can report a locale warning until its packages are updated.
