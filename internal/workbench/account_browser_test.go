package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAccountBrowserCanBeCreatedBeforeLogin(t *testing.T) {
	s := testServer(t)
	const endpoint = "/api/claude-account-browsers"
	if response := request(s, "POST", endpoint, "https://example.org", `{"label":"待核验"}`, true); response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin browser profile creation: %d", response.Code)
	}
	var profiles []desktopEntry
	for _, label := range []string{"工作", "个人"} {
		response := request(s, "POST", endpoint, s.origin, `{"label":"`+label+`"}`, true)
		var entry desktopEntry
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &entry) != nil {
			t.Fatalf("cannot create browser profile: %d", response.Code)
		}
		if !entry.BrowserProfile || entry.AccountBound || entry.Label != label || entry.Number == 0 || entry.AccountID != entry.ID {
			t.Fatal("browser profile was not saved as a named, unbound account")
		}
		profiles = append(profiles, entry)
	}
	if profiles[0].ID == profiles[1].ID || profiles[0].Number == profiles[1].Number {
		t.Fatal("two account browsers share a profile ID or account number")
	}
	list, err := s.loadClaudeAccounts()
	if err != nil || len(list.Accounts) != 2 || list.PendingLogin != "" {
		t.Fatal("persistent browser drafts must not rely on the active login slot")
	}
	selection, err := s.selectClaudeAccount("auto", false, "")
	if err != nil || selection.ID != "" {
		t.Fatal("unbound browser drafts changed the default Code launch")
	}
	account := list.find(profiles[0].ID)
	if account == nil || account.Enabled || account.guestID() != profiles[0].ID {
		t.Fatal("an unverified account became eligible for scheduling or lost its guest profile")
	}
	command, err := s.routeAccountCommand(context.Background(), account.ID, "true")
	if err != nil || !strings.Contains(command, "ACCOUNT_BROWSER="+accountBrowserOpener) ||
		!strings.Contains(command, "LOGIN_OWNER="+profiles[0].ID) {
		t.Fatal("unbound Code authentication did not select the permanent browser")
	}
}

func TestAccountBrowserBindingPreservesExitAndProfile(t *testing.T) {
	s := testServer(t)
	id, node, otherID := strings.Repeat("a", 24), strings.Repeat("b", 24), strings.Repeat("c", 24)
	browser := claudeAccount{ID: id, Source: "managed", BrowserProfile: true, DesktopInstanceID: id, ProxyNodeID: node, Label: "工作"}
	other := claudeAccount{ID: otherID, Source: "managed", Email: "other@example.org", Organization: "example"}
	list := claudeAccountList{Accounts: []claudeAccount{browser, other}}
	duplicate := claudeGuestSnapshot{LoggedIn: true, Email: other.Email, Organization: other.Organization}
	if _, err := s.archiveCodeReading(context.Background(), &list, id, duplicate); !errors.Is(err, errAccountBrowserIdentity) {
		t.Fatal("Code accepted another account's identity in this browser")
	}
	if changed, dest, restart := list.bindDesktop(id, duplicate); !changed || dest != id || restart || list.Accounts[0].DesktopStatus != "identity_conflict" {
		t.Fatal("Desktop login conflict moved or restarted the account browser")
	}
	snapshot := claudeGuestSnapshot{LoggedIn: true, Email: "work@example.org", Organization: "example"}
	if changed, dest, restart := list.bindDesktop(id, snapshot); !changed || dest != id || restart {
		t.Fatal("Desktop login did not bind the existing profile in place")
	}
	if err := s.archiveDefaultIfAvailable(t.Context(), &list, snapshot, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	list, err := s.loadClaudeAccounts()
	if err != nil || list.find(id) == nil || !list.find(id).CodeUnlinked || list.find(id).guestID() != id {
		t.Fatalf("default login discovery displaced the independent Code profile: %v", err)
	}
	if _, err := s.archiveCodeReading(t.Context(), &list, otherID, snapshot); err == nil {
		t.Fatal("another guest's Code login took over the independent profile")
	}
	selected, err := s.archiveCodeReading(context.Background(), &list, id, snapshot)
	if err != nil || selected.ID != id || selected.GuestID != id {
		t.Fatal("Code login did not use the account already bound by Desktop")
	}
	saved, err := s.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	got := saved.find(id)
	if got == nil || got.Email != snapshot.Email || got.CodeUnlinked || !got.BrowserProfile ||
		got.ProxyNodeID != node || got.DesktopInstanceID != id || got.Label != browser.Label {
		t.Fatal("binding changed the saved Chromium directory, name or exit")
	}
}

func TestAccountBrowserLegacyRegistration(t *testing.T) {
	h := newSSOHarness(t)
	s := h.server
	list, err := s.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	a := list.find(ssoTestAccountA)
	const desktop = "abababababababababababab"
	const recipient = "alice+claude@singularity-x.ai"
	a.DesktopInstanceID, a.BrowserProfile = desktop, false
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	id, err := s.ensureBoundManagedAccount(nil, "alice@singularity-x.ai", recipient)
	if err != nil || id != a.ID {
		t.Fatal("provision failed", err)
	}
	list, err = s.loadClaudeAccounts()
	if err != nil || !list.find(id).BrowserProfile || list.find(id).DesktopInstanceID != desktop {
		t.Fatal("profile not preserved")
	}
	list.find(id).BrowserProfile = false
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	employee := ssoSession{Accounts: map[string]string{id: recipient}}
	got, err := s.employeeBrowserAccount(employee, id)
	if err != nil || !got.BrowserProfile || got.DesktopInstanceID != desktop {
		t.Fatal("link migration failed", err)
	}
	list, err = s.loadClaudeAccounts()
	if err != nil || !list.find(id).BrowserProfile {
		t.Fatal("missing persisted profile")
	}
}

func TestAccountBrowserActiveLegacyMigration(t *testing.T) {
	// Run the real launch decision and final isolation check against a fake
	// guest. No system services, root commands or network namespaces are used.
	i := strings.Index(linuxAccountDesktop, "desktop_isolated()")
	if i < 0 {
		t.Fatal("missing isolation check")
	}
	j := strings.Index(linuxAccountDesktop[i:], "sudo systemctl reset-failed")
	k := strings.LastIndex(linuxAccountDesktop, "desktop_isolated || exit")
	if j < 0 || k < 0 {
		t.Fatal("missing migration gate")
	}
	gate := strings.NewReplacer("/proc/", "./proc/", "/run/", "./run/", "-S /run/", "-f ./run/", "-S $runtime", "-f $runtime").Replace(linuxAccountDesktop[i : i+j])
	for _, mode := range []string{"ok", "bad-slice", "bad-netns", "no-relay", "dead-relay", "shadowed", "bad-rule"} {
		t.Run(mode, func(t *testing.T) {
			script := `set -eu
route_id=abababababababababababab
scope=node-$route_id
unit=desktop-$route_id
runtime=./run/$unit
profile=persistent
action=browser
state=active
relay_pid=123
python3() { cat >/dev/null; [[ $mode != dead-relay ]]; }
slice=system.slice
systemctl() {
 case "$1 $2" in
 "is-active --quiet") [[ $state == active ]];;
 "show --property=MainPID") echo 123;;
 "show --property=Slice") echo "$slice";;
 *) exit 7;;
 esac
}
sudo() {
 case "$1 $2" in
 "systemctl stop") state=inactive;;
 "-n ip")
   if [[ "$*" == *" -S OUTPUT" ]]; then echo "-A OUTPUT rule"; [[ $mode != shadowed ]] || echo "-A OUTPUT other"; fi
   [[ $mode != bad-rule ]];;
 *) exit 8;;
 esac
}
mkdir -p proc/123/ns run/netns run/account-routes/$route_id "$runtime"
touch proc/123/ns/net "$runtime/account-browser.sock" run/account-routes/$route_id/browser.sock
ln proc/123/ns/net run/netns/net-$route_id
printf 'ACCOUNT_BROWSER_ROUTE=%s\0' "$route_id" >proc/123/environ
echo "0::/cagebrowser.slice/$unit.service" >proc/123/cgroup
` + gate + `
[[ $state == inactive ]] || exit 9
state=active
[[ $mode == bad-slice ]] || slice=cagebrowser.slice
[[ $mode == no-relay ]] || touch run/account-routes/$route_id/browser.sock.callback
[[ $mode != bad-netns ]] || rm run/netns/net-$route_id
` + linuxAccountDesktop[k:] + `
echo migrated
`
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = t.TempDir()
			cmd.Env = append(cmd.Environ(), "mode="+mode)
			out, err := cmd.CombinedOutput()
			if mode == "ok" {
				if err != nil || string(out) != "migrated\n" {
					t.Fatalf("migration failed: %v %s", err, out)
				}
			} else if cmd.ProcessState.ExitCode() != 2 {
				t.Fatalf("expected fail closed: %v %s", err, out)
			}
		})
	}
}

const desktopTestPath = "/api/desktop-instances/" + ssoTestAccountA + "/"

func desktopTestEmployee(t *testing.T) (*ssoHarness, string) {
	t.Helper()
	h := newSSOHarness(t)
	token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice")
	if h.request("GET", "/api/sso/status", token, "").Code != 200 {
		t.Fatal("session missing")
	}
	markTestVMRunning(t, h.server)
	return h, token
}

func submitDesktopTestJob(t *testing.T, h *ssoHarness, token, path, action string) Job {
	t.Helper()
	res := h.request("POST", path+action, token, "{}")
	var job Job
	if res.Code != 200 || json.Unmarshal([]byte(res.Body), &job) != nil || !job.Running || job.ID == "" || path != "/api/desktop-instances/"+job.Target+"/" {
		t.Fatalf("invalid admission: HTTP %d", res.Code)
	}
	return job
}

func assertDesktopDenied(t *testing.T, h *ssoHarness, token string) {
	t.Helper()
	for _, action := range []string{"vnc-credentials", "vnc", "input", "clipboard", "resize"} {
		method, body := "GET", ""
		if action == "resize" {
			method, body = "POST", `{"width":1024,"height":768}`
		}
		res := h.request(method, desktopTestPath+action, token, body)
		if res.Code != 409 || strings.Contains(res.Body, "password") || !strings.Contains(res.Body, "隔离校验") {
			t.Fatalf("%s missed isolation gate: HTTP %d", action, res.Code)
		}
	}
}

func TestAccountBrowserQueuedAndFailedMigration(t *testing.T) {
	h, token := desktopTestEmployee(t)
	s := h.server
	var calls atomic.Int32
	s.desktopAction = func(context.Context, string, claudeAccount, string) error {
		calls.Add(1)
		return errors.New("relay preparation failed")
	}
	func() {
		s.op.Lock()
		defer s.op.Unlock()
		job := submitDesktopTestJob(t, h, token, desktopTestPath, "browser")
		if res := h.request("GET", desktopTestPath+"jobs/"+job.ID, token, ""); res.Code != 200 || !strings.Contains(res.Body, `"running":true`) {
			t.Fatal("cannot follow queued job")
		}
		assertDesktopDenied(t, h, token)
		if calls.Load() != 0 {
			t.Fatal("action bypassed operation lock")
		}
	}()
	if job := awaitJobIdle(t, &s.jobs); job.Error == "" || calls.Load() != 1 {
		t.Fatal("expected failure before launch")
	}
	assertDesktopDenied(t, h, token)
}

func TestRevokedBindingCancelsQueuedDesktopAction(t *testing.T) {
	for _, mode := range []string{"disabled", "version", "logout", "dequeue"} {
		t.Run(mode, func(t *testing.T) {
			h, token := desktopTestEmployee(t)
			s := h.server
			var calls atomic.Int32
			s.desktopAction = func(context.Context, string, claudeAccount, string) error { calls.Add(1); return nil }
			func() {
				s.op.Lock()
				defer s.op.Unlock()
				submitDesktopTestJob(t, h, token, desktopTestPath, "stop")
				path := "/api/sso/refresh-binding"
				if mode == "logout" {
					path = "/api/sso/logout"
				} else {
					const email = "alice@singularity-x.ai"
					s.mailCtl.bindingResolver.(*fakeBindingResolver).set(email, mailBindingResolution{SSOEmail: email, ClaudeEmail: "alice+claude@singularity-x.ai", Activated: mode == "version", Epoch: "changed", Reason: "disabled"})
				}
				if mode != "dequeue" {
					if h.request("POST", path, token, "{}").Code != 200 {
						t.Fatal("revocation failed")
					}
					if !awaitJobIdle(t, &s.jobs).Canceled {
						t.Fatal("queue still live")
					}
				}
			}()
			if !awaitJobIdle(t, &s.jobs).Canceled || calls.Load() != 0 {
				t.Fatal("revoked desktop action executed")
			}
		})
	}
}

func TestAccountBrowserRuntimeReadiness(t *testing.T) {
	// Exercise the launcher from its real cleanup trap through its final gate.
	// Model guest sockets with files and advance each poll without sleeping.
	i := strings.LastIndex(linuxAccountDesktop, "\nok=\n")
	if i < 0 {
		t.Fatal("missing cleanup gate")
	}
	tail := strings.NewReplacer(". /usr/local/lib/desktop-start.sh", ":", "-S \"$2/", "-f \"$2/").Replace(linuxAccountDesktop[i:])
	for _, mode := range []string{"delayed", "timeout", "exited", "dead-pid", "isolation", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			script := `set -eu
runtime=. unit=desktop-test profile=persistent program=script base=. code=default action=start user=test
[[ $mode != legacy ]] || profile=legacy
props=()
touch script
desktop_start() { touch started; }
sudo() { [[ "$*" == "systemctl stop desktop-test.service" ]] && touch stopped; }
desktop_isolated() { [[ -e ready && $mode != isolation ]]; }
timeout() {
  [[ $1 == 35 && $2 == bash && -e started ]] || return 1
  shift 5
  (
    polls=0
    systemctl() {
      [[ "$*" == "is-active --quiet desktop-test.service" ]] || exit 9
      [[ $mode != exited || $polls -lt 2 ]]
    }
    sleep() {
      polls=$((polls+1))
      echo "$polls" > polls
      case $polls in
        1) touch vnc.sock; echo $$ > account-browser-pid;;
        2) echo $$ > app-pid; if [[ $mode == legacy ]]; then touch ready; fi;;
        3) if [[ $mode != timeout ]]; then touch account-browser.sock ready; fi
           if [[ $mode == dead-pid ]]; then echo invalid > app-pid; fi;;
        5) exit 124;;
      esac
    }
    source /dev/stdin
  )
}
` + tail
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = t.TempDir()
			cmd.Env = append(cmd.Environ(), "mode="+mode)
			out, err := cmd.CombinedOutput()
			success := mode == "delayed" || mode == "legacy"
			if (err == nil) != success || (!success && cmd.ProcessState.ExitCode() != 2) {
				t.Fatalf("readiness: %v %s", err, out)
			}
			exists := func(name string) bool { _, err := os.Stat(filepath.Join(cmd.Dir, name)); return err == nil }
			if exists("script") || exists("stopped") == success {
				t.Fatal("incorrect cleanup")
			}
			polls, _ := os.ReadFile(filepath.Join(cmd.Dir, "polls"))
			want := map[string]string{"delayed": "3", "timeout": "5", "exited": "2", "dead-pid": "3", "isolation": "3", "legacy": "2"}[mode]
			if strings.TrimSpace(string(polls)) != want {
				t.Fatalf("polls %q, want %s", polls, want)
			}
		})
	}
}
