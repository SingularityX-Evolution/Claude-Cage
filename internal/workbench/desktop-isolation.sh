desktop_isolated() {
  [[ $scope == node-* ]] || return 0
  local route=${scope#node-} pid
  [[ $route =~ ^[0-9a-f]{24}$ ]] || return 1
  pid=$(systemctl show --property=MainPID --value "$unit.service") || return 1
  [[ $pid =~ ^[1-9][0-9]*$ && /proc/$pid/ns/net -ef /run/netns/net-$route ]] || return 1
  [[ $(systemctl show --property=Slice --value "$unit.service") == cagebrowser.slice ]] || return 1
  grep -Fxq "0::/cagebrowser.slice/$unit.service" "/proc/$pid/cgroup" || return 1
  [[ -S /run/account-routes/$route/browser.sock && -S /run/account-routes/$route/browser.sock.callback ]] || return 1
  grep -Fzxq "ACCOUNT_BROWSER_ROUTE=$route" "/proc/$pid/environ" || return 1
  if [[ $profile == persistent ]]; then
    [[ -S $runtime/account-browser.sock ]] || return 1
  fi
  desktop_route "$route" "$relay_pid"
}

# Pin both listeners to the live relay announced over our SSH channel.
# A zero port is reserved for a local health check and creates no callback.
desktop_route() {
  local route=$1 relay=$2 table rules
  [[ $relay =~ ^[1-9][0-9]+$ && /proc/$relay/ns/net -ef /run/netns/net-$route ]] || return 1
  python3 -I - "$route" "$relay" <<'PYRELAY' || return 1
import socket, struct, sys
for suffix in (".callback", ""):
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(1)
        client.connect("/run/account-routes/" + sys.argv[1] + "/browser.sock" + suffix)
        peer = client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12)
        if struct.unpack("3i", peer)[0] != int(sys.argv[2]):
            sys.exit(1)
        if suffix:
            client.sendall(bytes(2))
            if client.recv(1) != b"P":
                sys.exit(1)
PYRELAY
  # This private namespace has one OUTPUT rule in each table. A preceding
  # ACCEPT would defeat a presence-only check.
  for table in raw nat; do
    rules=$(sudo -n ip netns exec "net-$route" iptables -t "$table" -S OUTPUT) || return 1
    [[ $(grep -c '^-A OUTPUT ' <<<"$rules") == 1 ]] || return 1
  done
  sudo -n ip netns exec "net-$route" iptables -t raw -C OUTPUT -m cgroup --path cagebrowser.slice -d 127.0.0.0/8 -p tcp --syn ! --dport 15302 -j DROP || return 1
  sudo -n ip netns exec "net-$route" iptables -t nat -C OUTPUT ! -d 127.0.0.0/8 -p tcp -j REDIRECT --to-ports 15301
}

desktop_generation() {
  local invocation pid
  systemctl is-active --quiet "$unit.service" || return 1
  invocation=$(systemctl show --property=InvocationID --value "$unit.service") || return 1
  pid=$(systemctl show --property=MainPID --value "$unit.service") || return 1
  [[ $invocation =~ ^[0-9a-f]{32}$ && $invocation != 00000000000000000000000000000000 && $pid =~ ^[1-9][0-9]+$ ]] || return 1
  printf '%s:%s' "$invocation" "$pid"
}

desktop_attest() {
  local before after
  before=$(desktop_generation) || return 1
  desktop_isolated || return 1
  after=$(desktop_generation) || return 1
  [[ $before == "$after" ]] || return 1
  printf '%s' "$after"
}
