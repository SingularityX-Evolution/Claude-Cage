#!/usr/bin/python3
"""Open external links in the current Linux Desktop's own display and network."""
from contextlib import closing
import json
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

LANG_RE = re.compile(r"^[A-Za-z]{2,3}(?:-[A-Za-z0-9]{2,8})*$")
POSIX_LOCALE_RE = re.compile(r"^([A-Za-z]{2,3})_([A-Za-z]{2,3})(?:\.[^@\s]+)?(?:@[^\s]+)?$")
DESKTOP_UPDATE_LOCALE_RE = re.compile(r"^[A-Za-z0-9-]+$")
DESKTOP_UPDATE_OPENER = "/usr/local/bin/xdg-open"


def claude_desktop_update(url):
    if url.scheme != "https" or url.username or url.password or url.port not in (None, 443):
        return False
    if (url.hostname or "").lower() != "code.claude.com" or url.fragment != "update":
        return False
    path = url.path.rstrip("/")
    if path == "/docs/desktop-linux":
        return True
    if path.startswith("/docs/") and path.endswith("/desktop-linux"):
        locale = path[len("/docs/"):-len("/desktop-linux")]
        return bool(DESKTOP_UPDATE_LOCALE_RE.fullmatch(locale))
    return False


def request_desktop_update():
    # Direct delivery succeeds in the shared network namespace. Account Desktops
    # running in an isolated network namespace cross into PID 1's netns to reach
    # the local workbench event stream, matching account-routes/*/open.
    commands = [
        [DESKTOP_UPDATE_OPENER, "--desktop-update"],
        [
            "sudo", "-n", "nsenter", "--net=/proc/1/ns/net",
            "setpriv", f"--reuid={os.getuid()}", f"--regid={os.getgid()}", "--init-groups",
            DESKTOP_UPDATE_OPENER, "--desktop-update",
        ],
    ]
    for command in commands:
        try:
            result = subprocess.run(
                command,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                timeout=5,
            )
            if result.returncode == 0:
                return True
        except (OSError, subprocess.SubprocessError):
            continue
    return False


def valid_language(value):
    value = (value or "").strip()
    return value if LANG_RE.match(value) else ""


def language_from_locale(value):
    match = POSIX_LOCALE_RE.match((value or "").strip())
    if not match:
        return ""
    return valid_language(f"{match.group(1).lower()}-{match.group(2).upper()}")


def read_env_file_language(path):
    try:
        for line in Path(path).read_text(encoding="utf-8", errors="replace").splitlines():
            key, sep, val = line.partition("=")
            if sep and key.strip() == "BROWSER_LANG":
                lang = valid_language(val.strip().strip("'\""))
                if lang:
                    return lang
    except OSError:
        pass
    return ""


def resolve_language(env=None, runtime_dir="", env_file="/etc/workbench/browser.env"):
    env = os.environ if env is None else env
    runtime_dir = runtime_dir or env.get("XDG_RUNTIME_DIR", "")
    if runtime_dir:
        try:
            lang = valid_language(Path(runtime_dir, "browser-language").read_text(encoding="utf-8", errors="replace"))
            if lang:
                return lang
        except OSError:
            pass
    for candidate in (
        valid_language(env.get("BROWSER_LANG", "")),
        read_env_file_language(env_file),
        language_from_locale(env.get("LC_ALL", "")),
        language_from_locale(env.get("LANG", "")),
    ):
        if candidate:
            return candidate
    return "en-US"


def save_language_prefs(profile_dir, lang):
    default_dir = Path(profile_dir) / "Default"
    default_dir.mkdir(parents=True, exist_ok=True)
    prefs_path = default_dir / "Preferences"
    data = {}
    try:
        parsed = json.loads(prefs_path.read_text(encoding="utf-8"))
        if isinstance(parsed, dict):
            data = parsed
    except (OSError, ValueError):
        pass
    intl = data.get("intl")
    if not isinstance(intl, dict):
        intl = {}
        data["intl"] = intl
    # A stock Chromium lists the base language after a regional tag (en-US, en).
    languages = ",".join(dict.fromkeys([lang, lang.split("-")[0]]))
    intl["accept_languages"] = languages
    intl["selected_languages"] = languages
    tmp_path = prefs_path.with_name("Preferences.tmp")
    tmp_path.write_text(json.dumps(data), encoding="utf-8")
    os.chmod(tmp_path, 0o600)
    os.replace(tmp_path, prefs_path)


def clean_environment(env=None):
    source = os.environ if env is None else env
    return {k: v for k, v in source.items() if not k.upper().startswith("CAGE_")}


def browser_flags(profile_dir, lang):
    return [
        "--user-data-dir=" + str(profile_dir),
        "--no-first-run",
        "--no-default-browser-check",
        "--disable-quic",
        "--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
        "--disable-blink-features=AutomationControlled",
        "--lang=" + lang,
        *(["--proxy-server=socks5://127.0.0.1:15302", "--proxy-bypass-list=<-loopback>"]
          if os.environ.get("ACCOUNT_BROWSER_ROUTE") else []),
    ]


def sign_in(url):
    if url.scheme != "https" or url.username or url.password or url.port not in (None, 443):
        return False
    path = url.path.removeprefix("/cai/")
    if not path.startswith("/"):
        path = "/" + path
    official = {"claude.ai", "claude.com", "platform.claude.com", "platform.anthropic.com", "console.anthropic.com"}
    if url.hostname in official:
        roots = ("/login", "/auth", "/oauth", "/sso", "/sso-callback", "/magic-link", "/desktop/authorize", "/desktop/callback", "/api/auth")
        return any(path == root or path.startswith(root + "/") for root in roots)
    provider = ((url.hostname == "api.workos.com" and path.startswith("/sso/")) or
                (url.hostname == "accounts.google.com" and path.startswith("/o/oauth2/")))
    redirects = parse_qs(url.query, keep_blank_values=True).get("redirect_uri", [])
    if not provider or len(redirects) != 1:
        return False
    try:
        callback = urlsplit(redirects[0])
        return (callback.scheme == "https" and not callback.username and not callback.password
                and callback.port in (None, 443) and callback.hostname in official)
    except ValueError:
        return False


MAX_ADDRESS = 8192


def browser_address(address):
    if len(address.encode("utf-8")) > MAX_ADDRESS or any(c.isspace() or ord(c) < 32 for c in address):
        raise ValueError("invalid browser address")
    if address in ("", "about:blank"):
        return address
    url = urlsplit(address)
    if url.scheme not in ("http", "https") or not url.hostname or url.username is not None or url.password is not None:
        raise ValueError("invalid browser address")
    return address


def send_account_address(path, address):
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as connection:
        connection.settimeout(5)
        connection.connect(str(path))
        connection.sendall(browser_address(address).encode("utf-8"))
        connection.shutdown(socket.SHUT_WR)
        return 0 if connection.recv(1) == b"1" else 1


def account_opener(args):
    if len(args) < 2 or not re.fullmatch(r"[a-f0-9]{24}", args[0]):
        return 2
    account, *args = args
    if args[0] == "--login-id":
        if len(args) < 3 or not re.fullmatch(r"[a-f0-9]{24}", args[1]):
            return 2
        args = args[2:]
    if len(args) != 1:
        return 2
    if args[0] == "--finish-login":
        # The account owns browser lifetime, including other browsing tabs.
        return 0
    data = sys.stdin.buffer.read(MAX_ADDRESS + 1).decode("utf-8") if args[0] == "--stdin" else args[0]
    return send_account_address(Path("/run", "desktop-" + account, "account-browser.sock"), data)


def close_browser_windows(children):
    # Closing a top-level window lets Chromium flush cookies on normal exit.
    # The same display can also contain Electron and other applications.
    from Xlib import X, display, error, protocol
    try:
        with closing(display.Display()) as connection:
            root = connection.screen().root
            clients = root.get_full_property(connection.intern_atom("_NET_CLIENT_LIST"), X.AnyPropertyType)
            windows = ([connection.create_resource_object("window", wid) for wid in clients.value]
                       if clients else root.query_tree().children)
            pids = {child.pid for child in children}
            wm_pid = connection.intern_atom("_NET_WM_PID")
            protocols = connection.intern_atom("WM_PROTOCOLS")
            close = connection.intern_atom("WM_DELETE_WINDOW")
            for window in windows:
                try:
                    owner = window.get_full_property(wm_pid, X.AnyPropertyType)
                    if owner and owner.value[0] in pids and close in (window.get_wm_protocols() or []):
                        window.send_event(protocol.event.ClientMessage(
                            window=window, client_type=protocols, data=(32, [close, X.CurrentTime, 0, 0, 0])))
                except error.BadWindow:
                    continue
            connection.sync()
    except (error.DisplayError, error.ConnectionClosedError):
        pass


def register_callback(address, route):
    url = urlsplit(address)
    if not sign_in(url) or url.path not in ("/oauth/authorize", "/cai/oauth/authorize"):
        return
    targets = parse_qs(url.query, keep_blank_values=True).get("redirect_uri", [])
    if not targets:
        return
    if len(targets) != 1:
        raise ValueError("ambiguous callback")
    target = urlsplit(targets[0])
    if target.scheme != "http":
        return
    if (target.hostname not in ("localhost", "127.0.0.1") or target.username is not None
            or target.path != "/callback" or not target.port or target.port < 1024
            or target.port in (15301, 15302, 15900, 18500, 18962)):
        raise ValueError("invalid callback")
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as connection:
        connection.settimeout(2)
        connection.connect(f"/run/account-routes/{route}/browser.sock.callback")
        connection.sendall(target.port.to_bytes(2, "big"))
        if connection.recv(1) != b"1":
            raise ValueError("callback not listening")


def navigation_file(address, runtime):
    if not address or address == "about:blank":
        return "about:blank"
    # A random, private file carries the URL to the existing Chromium profile.
    # Use replace so the bootstrap page does not remain in tab history.
    with tempfile.NamedTemporaryFile(mode="w", dir=runtime, prefix="open-", suffix=".html", delete=False) as page:
        target = json.dumps(address).replace("<", r"\u003c")
        page.write('<meta name="referrer" content="no-referrer"><script>location.replace(' + target + ')</script>')
    return Path(page.name).as_uri()


def serve_account_browser(browser_only):
    # This process inherits the selected Desktop display, keyring and network
    # namespace. Only its workspace user can reach this filesystem socket.
    runtime = Path(os.environ["XDG_RUNTIME_DIR"])
    route = os.environ.get("ACCOUNT_BROWSER_ROUTE", "")
    if not re.fullmatch(r"[0-9a-f]{24}", route) or not os.path.samefile("/proc/self/ns/net", "/run/netns/net-" + route):
        return 1
    profile = Path.home() / ".config/chromium"
    browser = shutil.which("chromium") or shutil.which("google-chrome-stable")
    if not browser:
        return 1
    lang = resolve_language(os.environ, str(runtime))
    env = clean_environment()
    env.pop("CLAUDE_CONFIG_DIR", None)
    flags = browser_flags(profile, lang)
    children = []

    def open_address(address):
        nonlocal children
        address = browser_address(address)
        children = [child for child in children if child.poll() is None]
        if not children:
            save_language_prefs(profile, lang)
        elif not address and browser_only:
            return
        register_callback(address, route)
        child = subprocess.Popen(
            [browser, *flags, navigation_file(address, runtime)], env=env,
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        # Chromium normally forwards a new tab to its profile's existing
        # process and exits. Report an immediate startup or forwarding error.
        try:
            code = child.wait(timeout=0.5)
        except subprocess.TimeoutExpired:
            children.append(child)
        else:
            if code:
                raise OSError("browser could not open the page")

    def stop(_signum, _frame):
        raise SystemExit(0)

    path = runtime / "account-browser.sock"
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as server:
        server.bind(str(path))
        try:
            path.chmod(0o600)
            server.listen(8)
            server.settimeout(0.5)
            signal.signal(signal.SIGTERM, stop)
            if browser_only:
                open_address("")
            while not browser_only or any(child.poll() is None for child in children):
                for page in runtime.glob("open-*.html"):
                    if time.time() - page.stat().st_mtime > 30:
                        page.unlink(missing_ok=True)
                try:
                    connection, _ = server.accept()
                except TimeoutError:
                    continue
                with connection:
                    connection.settimeout(2)
                    try:
                        with connection.makefile("rb") as incoming:
                            open_address(incoming.read(MAX_ADDRESS + 1).decode("utf-8"))
                        connection.sendall(b"1")
                    except (OSError, ValueError):
                        # A failed open closes this request without exposing its URL.
                        pass
        finally:
            signal.signal(signal.SIGTERM, signal.SIG_IGN)
            path.unlink(missing_ok=True)
            running = [child for child in children if child.poll() is None]
            if running:
                try:
                    close_browser_windows(running)
                    deadline = time.monotonic() + 3
                    for child in running:
                        child.wait(timeout=max(0, deadline - time.monotonic()))
                except (OSError, ImportError, subprocess.TimeoutExpired):
                    pass
                finally:
                    for child in running:
                        if child.poll() is None:
                            child.terminate()
                    deadline = time.monotonic() + 2
                    for child in running:
                        try:
                            child.wait(timeout=max(0, deadline - time.monotonic()))
                        except subprocess.TimeoutExpired:
                            break
    return 0


def main(address):
    if len(address) > 8192 or any(ord(c) < 32 for c in address):
        return 2
    url = urlsplit(address)
    if url.scheme not in ("http", "https") or not url.hostname:
        return 2
    if claude_desktop_update(url) and request_desktop_update():
        return 0
    browser = shutil.which("chromium") or shutil.which("google-chrome-stable")
    if not browser:
        return 1
    temporary = os.environ["XDG_RUNTIME_DIR"]
    lang = resolve_language(os.environ, temporary)
    env = clean_environment(os.environ)
    regular = Path.home() / ".config/chromium"
    scope = Path(temporary, "account-scope")
    if scope.is_file():
        fields = scope.read_text(encoding="ascii").split()
        if not fields or not re.fullmatch(r"[0-9a-f]{24}", fields[0]):
            return 2
        regular = Path.home() / ".local/share/workbench/default-desktop-browsers" / fields[0]
    if Path(temporary, "account-browser").is_file():
        return send_account_address(Path(temporary, "account-browser.sock"), address)
    if not sign_in(url) or Path("/etc/workbench/login-browser-mode").exists():
        try:
            save_language_prefs(regular, lang)
        except OSError:
            pass
        os.execve(browser, [browser, *browser_flags(regular, lang), navigation_file(address, temporary)], env)
    # Each sign-in gets a disposable profile directory in the private runtime
    # directory instead of --incognito, isolating cookies and concurrent flows
    # without setting incognito-detection signals. systemd removes the runtime
    # directory on stop even after an interrupted login.
    with tempfile.TemporaryDirectory(prefix="login-", dir=temporary) as profile:
        try:
            save_language_prefs(profile, lang)
        except OSError:
            pass
        return subprocess.call([browser, *browser_flags(profile, lang), navigation_file(address, profile)], env=env)


if __name__ == "__main__":
    try:
        args = sys.argv[1:]
        if len(args) == 2 and args[0] == "--serve" and args[1] in ("browser", "start"):
            sys.exit(serve_account_browser(args[1] == "browser"))
        if args and args[0] == "--account-id":
            result = account_opener(args[1:])
            if result == 1:
                print("账号浏览器未能打开页面，请先打开此配置。", file=sys.stderr)
            sys.exit(result)
        sys.exit(main(args[0]) if len(args) == 1 else 2)
    except (OSError, ValueError):
        if len(sys.argv) > 1 and sys.argv[1] == "--account-id":
            print("账号浏览器未能打开页面，请先打开此配置。", file=sys.stderr)
        sys.exit(1)
