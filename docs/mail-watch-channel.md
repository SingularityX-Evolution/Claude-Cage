# Host-native Tailcat private channel

The host `cage serve` controller connects to Mac mini services (`LocalMailWatch`
on remote port `18746` and `ClashSubscription` on remote port `18444`) over a
host-only userspace WireGuard data plane (`tailcat`) using private internal
hostnames:

- `http://mailwatch.mini.tailcat` (override: `CAGE_TAILCAT_MAIL_HOST`) → remote `127.0.0.1:18746`
- `http://clashsub.mini.tailcat` (override: `CAGE_TAILCAT_CLASH_HOST`) → remote `127.0.0.1:18444`

No kernel TUN device, `/etc/hosts` edit, or public DNS `TXT` record is used,
and no Tailcat binary, private key, peer address, or tunnel port ever enters the
Debian guest VM.

## Host controller configuration

Only the host `cage serve` process reads these environment variables:

| Variable | Meaning |
| --- | --- |
| `CAGE_TAILCAT_KEY_FILE` | Absolute path to the host's `0600` Tailcat client private key JSON (`client.private.json`). |
| `CAGE_TAILCAT_ADDRESS_FILE` | Absolute path to the host's `0600` file containing the peer Tailcat address (`tc...`). |
| `CAGE_TAILCAT_MAIL_HOST` | Optional override for the private mail service hostname (default `mailwatch.mini.tailcat`). |
| `CAGE_TAILCAT_CLASH_HOST` | Optional override for the private Clash subscription hostname (default `clashsub.mini.tailcat`). |
| `LOCAL_MAIL_WATCH_BASE_URL` | Set to `http://mailwatch.mini.tailcat` (or `http://127.0.0.1:<port>` for local single-host tests). |
| `LOCAL_MAIL_WATCH_TOKEN` | Service-to-service bearer token (never sent to the UI, logs, or guest). |

The controller validates that both `CAGE_TAILCAT_KEY_FILE` and
`CAGE_TAILCAT_ADDRESS_FILE` are absolute, non-symlink, regular `0600` files
before starting a single managed `tailcat forward --bind=127.0.0.1 <peer>
0:18746 0:18444` child process tied to the controller's lifetime context. If
either file is missing, unreadable, or has unsafe permissions, requests fail
closed without falling back to public DNS or host proxies.

### HTTP proxy bypass and SSRF protection

- Both `.tailcat` transports explicitly set `Proxy: nil`, so host
  `HTTP_PROXY`, `HTTPS_PROXY`, and `ALL_PROXY` variables (even poisoned ones)
  never intercept private service traffic.
- Public HTTPS Clash subscription transports refuse any HTTP redirect targeting
  a `*.tailcat` hostname.
- Standard loopback services (`127.0.0.1`, `localhost`, `[::1]`) retain
  explicit proxy bypass for single-host testing.

## Mac mini server port policy

The Mac mini `Tailcat-HK` LaunchDaemon runs `tailcat serve` bound to its
`--allow=nodekey:<client-pubkey>` allowlist and forwards only explicit loopback
targets:

- `18746:127.0.0.1:18746` (`LocalMailWatch`)
- `18444:127.0.0.1:18444` (`ClashSubscription`)
- `ssh` (key-authenticated administrative SSH)

Never enable `0.0.0.0` listeners or anonymous access. Keep private key files
(`listener.private.json` on the mini, `client.private.json` on the host) mode
`0600` and excluded from git, logs, and API responses.

## Migrating away from the temporary SSH loopback tunnel

Before host-native Tailcat integration, the isolated pilot used a per-user SSH
LaunchAgent (`ai.singularityx.cage-mailwatch-tunnel`) forwarding
`127.0.0.1:18747 -> 127.0.0.1:18746`.

To cut over an isolated pilot to host-native Tailcat while keeping fast rollback:

1. Back up `pilot.env` and verify `CAGE_TAILCAT_KEY_FILE` and
   `CAGE_TAILCAT_ADDRESS_FILE` are `0600` files.
2. Update `pilot.env`:
   - `LOCAL_MAIL_WATCH_BASE_URL=http://mailwatch.mini.tailcat`
   - `CAGE_TAILCAT_KEY_FILE=<abs-path-to-client.private.json>`
   - `CAGE_TAILCAT_ADDRESS_FILE=<abs-path-to-mac-address.txt>`
3. Stop the temporary SSH tunnel job (the plist remains on disk for rollback):
   ```sh
   launchctl bootout "gui/$(id -u)/ai.singularityx.cage-mailwatch-tunnel"
   ```
4. Restart the pilot workbench and verify `GET /api/mail` reports live sync.

To roll back if ever needed, restore `LOCAL_MAIL_WATCH_BASE_URL=http://127.0.0.1:18747`
and re-bootstrap the SSH plist:

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/ai.singularityx.cage-mailwatch-tunnel.plist"
```

### Retaining `cloudflared` until cutover sign-off

Keep the two existing `cloudflared` processes on the Mac mini (`18746` and
`18444`) running untouched during validation. Only stop or unload those
LaunchAgents after operators explicitly sign off on the host-native Tailcat
cutover.
