# LocalMailWatch pilot channel

The workbench at `http://localhost:17779` sends mail-watch requests to
`http://127.0.0.1:18747`. A per-user launchd job on the Cage Mac forwards that
socket over SSH to LocalMailWatch on the mini at `127.0.0.1:18746`. The pilot
no longer depends on a temporary trycloudflare.com hostname. The mini's other
tunnels can run independently. Local port 18746 was already occupied.

## Install the tunnel

The `mac-mini` SSH alias must already work in batch mode with a verified host
key from the launchd user session. On this Mac the alias reaches SSH through
local port 22222. That connection must also be available after login. Run the following on the Cage Mac after
checking that port 18747 is free.

```sh
lsof -nP -iTCP:18747 -sTCP:LISTEN
ssh -o BatchMode=yes -o StrictHostKeyChecking=yes mac-mini \
  "curl --noproxy '*' -fsS -o /dev/null http://127.0.0.1:18746/health"
```

Install a user LaunchAgent at
`~/Library/LaunchAgents/ai.singularityx.cage-mailwatch-tunnel.plist` with
these values. Supply absolute paths for both log files in the plist.

| launchd key | Value |
| --- | --- |
| Label | `ai.singularityx.cage-mailwatch-tunnel` |
| ProgramArguments | Each argument of the command below as a separate string |
| RunAtLoad, KeepAlive | Boolean true |
| ThrottleInterval | Integer 10 seconds |
| StandardErrorPath, StandardOutPath | Files under `~/.cage-mail-pilot/logs/` named `mailwatch-tunnel.err` and `mailwatch-tunnel.out` respectively |

```sh
/usr/bin/ssh -NT -o BatchMode=yes -o StrictHostKeyChecking=yes \
  -o ExitOnForwardFailure=yes -o ServerAliveInterval=30 \
  -o ServerAliveCountMax=3 -o ConnectTimeout=10 \
  -L 127.0.0.1:18747:127.0.0.1:18746 mac-mini
```

Set `LOCAL_MAIL_WATCH_BASE_URL=http://127.0.0.1:18747` in the isolated
pilot's `pilot.env` and restart its workbench. The existing server-side
credential and mailbox mappings still apply. Never put the credential in the
SSH command or plist.

## Operate and diagnose

```sh
label=ai.singularityx.cage-mailwatch-tunnel
domain=gui/$(id -u)
launchctl bootstrap "$domain" "$HOME/Library/LaunchAgents/$label.plist"
launchctl list "$label"
curl --noproxy '*' -fsS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18747/health
launchctl kickstart -k "$domain/$label"
# Repeat the health check after the replacement SSH process connects.
# To stop the job for this login session:
launchctl bootout "$domain/$label"
```

A bind failure makes SSH exit. Three missed server-alive replies let SSH
detect a broken connection. While the user session is active, launchd starts
a new process after an exit and throttles rapid restarts. A local listener can
still exist when the remote service is unavailable. A 200 from the health
check confirms the full path to the service. If it fails, inspect the SSH
error log, the local port owner, and the service on the mini. Bootstrapping
the plist again after bootout restores the job.

## HTTP routing

The workbench mail-watch and OIDC transports explicitly send loopback requests
directly, including localhost and bracketed IPv6 loopback URLs. Remote requests
retain Go's default proxy selection. Go already exempts ordinary loopback
hosts in its environment proxy function. The explicit check keeps the
direct-connection contract independent of that fallback. Managed account
proxy routing uses separate transports.

The Go tests cover production task creation, status polling and original
message retrieval against a local HTTP server with poisoned proxy variables.
A separate proxy-selection test exercises IPv4, IPv6 and localhost with an
unconditional proxy fallback and checks that a remote host uses the fallback.

The Python host-tools relay also opens its local MCP bridge directly. Its
end-to-end relay test sets an unreachable proxy and clears both forms of
the no-proxy variable.
