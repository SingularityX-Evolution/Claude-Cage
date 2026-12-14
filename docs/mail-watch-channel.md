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
| `CAGE_TAILCAT_ADDRESS_FILE` | Optional absolute path to the host's `0600` file containing the peer Tailcat gateway address (`tc...`). Defaults to `<profile>/tailcat-gateway.addr` when present. |
| `CAGE_TAILCAT_KEY_FILE` | Optional override path to an explicit `0600` Tailcat client private key JSON. Leave unset in standard multi-employee desktop deployments so each profile automatically generates and persists its own unique `0600` `<profile>/tailcat-device.private.json` key. |
| `CAGE_TAILCAT_MAIL_HOST` | Optional override for the private mail service hostname (default `mailwatch.mini.tailcat`). |
| `CAGE_TAILCAT_CLASH_HOST` | Optional override for the private Clash subscription hostname (default `clashsub.mini.tailcat`). |
| `LOCAL_MAIL_WATCH_BASE_URL` | Set to `http://mailwatch.mini.tailcat` (or `http://127.0.0.1:<port>` for local single-host tests). |
| `LOCAL_MAIL_WATCH_TOKEN` | Service-to-service bearer token (never sent to the UI, logs, or guest). |

### Per-device WireGuard keys and `<key_file>.lock` anti-kicking protection

Sharing a single WireGuard client `nodekey` across two concurrent `tailcat`
processes (for example, an operator's personal SSH tunnel agent and a Cage
sidecar, or two employee laptops) causes DERP `dup client` disconnects and
handshake thrashing. To prevent this by construction:

1. **Per-device auto-generated key**: When `CAGE_TAILCAT_KEY_FILE` is omitted,
   `cage serve` automatically invokes `tailcat genkey --client` once per
   profile and persists a unique `0600` key at
   `<profile>/tailcat-device.private.json`. Never bundle or share an operator's
   SSH client key across employee devices.
2. **Exclusive `<key_file>.lock` + active port probe**: Before starting
   `tailcat forward --bind=127.0.0.1 <peer> 0:18746 0:18444`, the controller
   acquires an exclusive OS file lock on `<key_file>.lock`. Two `tailcat`
   processes can never run concurrently with the same private key on the same
   host:
   - If another live process already holds `<key_file>.lock` for the exact same
     peer (matched by SHA-256 hash, never storing raw `tc...` addresses in the
     lock file) and its advertised loopback listener passes a live TCP probe,
     the caller safely reuses that active port without spawning a duplicate
     process.
   - If `<key_file>.lock` is held for a different peer or no healthy listener
     is available, the dial fails closed (`Tailcat key is already in use by
     another process`).
3. **Strict file validation**: Both the peer address file and the client key
   file must be absolute, non-symlink, regular `0600` files. If validation
   fails, requests fail closed without falling back to public DNS or host
   proxies.

### HTTP proxy bypass and SSRF protection

- Both `.tailcat` transports explicitly set `Proxy: nil`, so host
  `HTTP_PROXY`, `HTTPS_PROXY`, and `ALL_PROXY` variables (even poisoned ones)
  never intercept private service traffic.
- Public HTTPS Clash subscription transports refuse any HTTP redirect targeting
  a `*.tailcat` hostname.
- Standard loopback services (`127.0.0.1`, `localhost`, `[::1]`) retain
  explicit proxy bypass for single-host testing.

## Mac mini dual-gateway isolation policy

To isolate operator administration from multi-employee Cage clients with zero
DERP session contention:

1. **Operator admin daemon (`local.tailcat.hk-listener`, root LaunchDaemon)**:
   - Reserved exclusively for operator SSH maintenance and admin console access
     via `--allow=nodekey:<operator-pubkey>`.
   - Serves `ssh`, `18746:127.0.0.1:18746`, and `18444:127.0.0.1:18444`.
   - Never share its client private key with Cage desktop profiles.
2. **Dedicated Cage client gateway (`local.cage.tailcat-gateway`, user LaunchAgent)**:
   - Runs under the unprivileged `mc_mini_8_256` LaunchAgent (`KeepAlive`,
     `Umask 077`, no `sudo` required) with its own persistent `0600` server key
     (`~/Library/Application Support/LocalMailWatch/cage-gateway-server.private.json`,
     generated via `tailcat genkey --fixed-region --psk=true`).
   - Serves **only** `18746:127.0.0.1:18746` and `18444:127.0.0.1:18444` with
     `--full-address --psk=true` (writing its persistent `0600` address to
     `~/Library/Application Support/LocalMailWatch/cage-gateway.addr`).
   - **Strictly forbids `ssh` and `no-auth-ssh`**. Security is enforced in
     depth by WireGuard PSK (`--psk=true`), `LocalMailWatch` per-service
     `Bearer <local.key>`, single-identity `X-Cage-SSO-Email` scoping, and
     independent `admin.key` isolation on `/admin` and `/v1/admin/*` (which
     rejects `local.key` and Cloudflare proxy headers with `403`).

Never enable `0.0.0.0` listeners or anonymous access. Keep all private key and
gateway address files (`listener.private.json`,
`cage-gateway-server.private.json`, `cage-gateway.addr`,
`tailcat-device.private.json`) mode `0600` and excluded from git, logs, and API
responses.

## Migrating a pilot or employee profile to the dedicated client gateway

1. Place the `0600` gateway address file at `<profile>/tailcat-gateway.addr`
   (or set `CAGE_TAILCAT_ADDRESS_FILE=<abs-path>`).
2. Leave `CAGE_TAILCAT_KEY_FILE` unset so the profile automatically generates
   and persists its own `0600` `<profile>/tailcat-device.private.json`.
3. Set `LOCAL_MAIL_WATCH_BASE_URL=http://mailwatch.mini.tailcat`.
4. Stop any legacy per-user SSH loopback forwarder (`ai.singularityx.cage-mailwatch-tunnel`)
   if still loaded, then restart the workbench and verify `GET /api/mail`
   reports live sync.

### Retaining `cloudflared` until cutover sign-off

Keep the two existing `cloudflared` processes on the Mac mini (`18746` and
`18444`) running untouched during validation. Only stop or unload those
LaunchAgents after operators explicitly sign off on the host-native Tailcat
cutover.
