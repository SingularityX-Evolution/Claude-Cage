//go:build !windows

package workbench

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Substitute the guest launch and SSH. Exercise the real HTTP handlers, job admission,
// per-instance generation checks and WebSocket proxy with an echo transport.
func TestAccountBrowserDesktopIsolation(t *testing.T) {
	host := newFakeSSHHost(t)
	host.dir(t, "usr/bin")
	state := host.path("state")
	set := func(value string) {
		t.Helper()
		if os.WriteFile(state, []byte(value), 0600) != nil {
			t.Fatal("fixture state")
		}
	}
	script := "#!" + host.bash + "\nstate=$(cat '" + state + "')\n" + `
command=${!#}
case "$command" in
  *"UNIX-CONNECT:"*) [[ $state != swapped && $command == *"desktop_attest"* && $command == *"printf G"* ]] || exit 2; printf G; exec cat;;
  *"/password"*) printf '%08d1' 0;;
  *"desktop-auth-browser.py --account-id"*) exit 0;;
  *"desktop_attest"*)
    if [[ $command == *"unit=desktop-` + ssoTestAccountB + `;"* ]]; then state=ok; fi
    case "$state" in
      legacy|bad-rule) exit 1;;
      restart) printf '%032d:123' 2;;
      pid) printf '%032d:321' 1;;
      *) printf '%032d:123' 1;;
    esac;;
  *) exit 1;;
esac
`
	if os.WriteFile(host.path("usr/bin/ssh"), []byte(script), 0755) != nil {
		t.Fatal("fixture transport")
	}
	h, alice := desktopTestEmployee(t)
	s := h.server
	bob := h.loginAs("subject-bob", "bob@singularity-x.ai", "Bob")
	h.status(bob)
	list, err := s.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	s.accountNetworks.links = map[string]*accountNetworkLink{}
	for _, id := range []string{ssoTestAccountA, ssoTestAccountB} {
		s.accountNetworks.links[id] = &accountNetworkLink{node: list.find(id).ProxyNodeID, pid: 456, done: make(chan struct{}), cancel: func() {}}
	}
	s.desktopAction = func(context.Context, string, claudeAccount, string) error { return nil }
	const other = "/api/desktop-instances/" + ssoTestAccountB + "/"
	check := func(token, path string) {
		t.Helper()
		if got := h.request("GET", path+"vnc-credentials", token, ""); got.Code != 200 || !strings.Contains(got.Body, "password") || !strings.Contains(got.Body, `"isolation_verified":true`) || !strings.Contains(got.Body, `"assignedEmail"`) {
			t.Fatalf("credentials HTTP %d", got.Code)
		}
	}
	launch := func(token, path string) {
		t.Helper()
		job := submitDesktopTestJob(t, h, token, path, "browser")
		if final := awaitJobIdle(t, &s.jobs); final.Error != "" || final.Canceled {
			t.Fatal("verified launch failed", final.Error)
		}
		if res := h.request("GET", path+"jobs/"+job.ID, token, ""); res.Code != 200 || !strings.Contains(res.Body, `"running":false`) {
			t.Fatal("missing completion")
		}
		check(token, path)
	}
	set("legacy")
	launch(bob, other)
	assertDesktopDenied(t, h, alice)
	func() {
		s.op.Lock()
		defer s.op.Unlock()
		submitDesktopTestJob(t, h, alice, desktopTestPath, "start")
		assertDesktopDenied(t, h, alice)
		check(bob, other)
		set("bad-rule")
	}()
	if awaitJobIdle(t, &s.jobs).Error == "" {
		t.Fatal("script rejection ignored")
	}
	set("ok")
	assertDesktopDenied(t, h, alice)
	launch(alice, desktopTestPath)
	for _, mode := range []string{"restart", "pid", "bad-rule"} {
		set(mode)
		assertDesktopDenied(t, h, alice)
		check(bob, other)
		if mode == "bad-rule" {
			set("ok")
		}
		assertDesktopDenied(t, h, alice)
		launch(alice, desktopTestPath)
	}
	req := httptest.NewRequest("GET", h.app.URL, nil)
	req.Header.Set("Origin", h.app.URL)
	req.AddCookie(&http.Cookie{Name: s.cookieName(), Value: s.session})
	req.AddCookie(&http.Cookie{Name: s.ssoCookieName(), Value: alice})
	url := "ws" + strings.TrimPrefix(h.app.URL, "http") + desktopTestPath + "vnc?connection=local"
	set("swapped")
	if ws, res, err := websocket.DefaultDialer.Dial(url, req.Header); err == nil || ws != nil || res == nil || res.StatusCode != 409 {
		t.Fatal("upgraded before guest recheck")
	} else {
		res.Body.Close()
	}
	set("ok")
	launch(alice, desktopTestPath)
	ws, res, err := websocket.DefaultDialer.Dial(url, req.Header)
	if err != nil || res.StatusCode != 101 {
		t.Fatal("verified VNC upgrade refused")
	}
	defer ws.Close()
	resolver := s.mailCtl.bindingResolver.(*fakeBindingResolver)
	resolver.setError(context.DeadlineExceeded)
	if res := h.request("POST", "/api/sso/refresh-binding", alice, "{}"); res.Code != 200 || !strings.Contains(res.Body, `"activated":true`) {
		t.Fatal("first timeout revoked active desktop")
	}
	check(alice, desktopTestPath)
	resolver.setError(nil)
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if ws.WriteMessage(websocket.BinaryMessage, []byte("probe")) != nil {
		t.Fatal("VNC write failed")
	}
	if _, b, err := ws.ReadMessage(); err != nil || string(b) != "probe" {
		t.Fatal("VNC proxy failed")
	}
	func() {
		s.op.Lock()
		defer s.op.Unlock()
		submitDesktopTestJob(t, h, alice, desktopTestPath, "stop")
		assertDesktopDenied(t, h, alice)
		if _, _, err := ws.ReadMessage(); err == nil || os.IsTimeout(err) {
			t.Fatal("old VNC survived admission")
		}
	}()
	awaitJobIdle(t, &s.jobs)
	assertDesktopDenied(t, h, alice)
	check(bob, other)
}
