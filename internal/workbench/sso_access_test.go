package workbench

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSSOAuthorizationBoundary(t *testing.T) {
	h := newSSOHarness(t)
	h.idp.mutate = func(m map[string]any) { m["isAdmin"] = true }
	token, err := h.loginWithMutate()
	if err != nil || h.status(token).Employee.IsAdmin {
		t.Fatal("provider privilege affected local authorization")
	}
	for _, path := range []string{"/api/remote/manifest", "/api/host-cli", "/api/agent/native", "/api/client/context", "/api/mobile-pair", "/api/projects/directories", "/api/settings", "/api/host-tools", "/api/vault", "/api/diagnostics", "/api/vnc", "/api/audio", "/api/clipboard", "/api/claude-desktop/vnc", "/plugin-views/demo", "/api/unregistered"} {
		if got := h.request("GET", path, "", "").Code; got != 401 {
			t.Errorf("anonymous %s = %d", path, got)
		}
		if got := h.request("GET", path, token, "").Code; got != 403 {
			t.Errorf("employee %s = %d", path, got)
		}
	}
	for _, path := range []string{"/api/desktops", "/api/desktop-instances", "/api/claude-accounts", "/api/mail"} {
		response := h.request("GET", path, token, "")
		if response.Code != 200 || !strings.Contains(response.Body, ssoTestAccountA) || strings.Contains(response.Body, ssoTestAccountB) || strings.Contains(response.Body, `"id":"default"`) {
			t.Errorf("incorrect catalog on %s (HTTP %d)", path, response.Code)
		}
	}
	if got := h.requestWithConnection("GET", "/api/mail", token, "", "disconnected").Code; got != http.StatusConflict {
		t.Errorf("standalone gateway accepted stale connection (HTTP %d)", got)
	}
	for _, action := range []string{"vnc", "vnc-credentials", "clipboard", "input", "start", "stop", "resize", "browser", "browser-ip", "browser-claude", "metadata"} {
		method, body := "GET", ""
		switch action {
		case "start", "stop", "resize", "browser", "browser-ip", "browser-claude", "metadata":
			method, body = "POST", `{"label":"example"}`
		}
		if got := h.request(method, "/api/desktop-instances/"+ssoTestAccountB+"/"+action, token, body).Code; got != 403 {
			t.Errorf("foreign desktop %s = %d", action, got)
		}
	}
	if got := h.request("GET", "/api/desktop-instances/"+ssoTestAccountA+"/vnc", token, "").Code; got != 409 {
		t.Errorf("own offline desktop = %d", got)
	}
	for _, path := range []string{"/api/account-browser", "/api/claude-account-browsers"} {
		for _, body := range []string{`{}`, `{"account_id":""}`, `{"account_id":"` + ssoTestAccountB + `"}`} {
			if got := h.request("POST", path, token, body).Code; got != 403 {
				t.Errorf("browser admission = %d", got)
			}
		}
		if got := h.request("POST", path, token, `{"account_id":"`+ssoTestAccountA+`"}`).Code; got != 200 {
			t.Errorf("own browser = %d", got)
		}
	}
	if list, err := h.server.loadClaudeAccounts(); err != nil || len(list.Accounts) != 2 {
		t.Fatal("unexpected provisioning")
	}
	for _, action := range []string{"update", "delete", "cancel", "scheduling", "join", "refresh_default"} {
		if got := h.request("POST", "/api/claude-accounts", token, `{"action":"`+action+`","id":"`+ssoTestAccountA+`"}`).Code; got != 403 {
			t.Errorf("operator mutation %s = %d", action, got)
		}
	}
	for _, kind := range []string{"shell", "claude"} {
		if got := h.request("POST", "/api/terminals", token, `{"kind":"`+kind+`","claude_account_id":"`+ssoTestAccountA+`"}`).Code; got != 403 {
			t.Errorf("shared PTY %s = %d", kind, got)
		}
	}
	h.server.remote.setRemote(true)
	for _, tc := range []struct {
		path, token string
		want        int
	}{{"/api/mail", "", 401}, {"/api/mail", token, 403}, {"/api/sso/status", "", 200}, {"/", "", 200}} {
		if got := h.request("GET", tc.path, tc.token, "").Code; got != tc.want {
			t.Errorf("gateway %s=%d", tc.path, got)
		}
	}
}

func TestSSOLocalOperator(t *testing.T) {
	h := newSSOHarness(t)
	data, err := os.ReadFile(h.identity)
	if err != nil {
		t.Fatal(err)
	}
	var mapping mailIdentityFile
	if json.Unmarshal(data, &mapping) != nil {
		t.Fatal("fixture mapping")
	}
	mapping.Employees[0].Role = "admin"
	h.env["CAGE_SSO_ADMIN_SUBJECT"] = "subject-alice"
	if err := writePrivate(h.identity, mapping); err != nil {
		t.Fatal(err)
	}
	token, err := h.loginWithMutate()
	if err != nil || !h.status(token).Employee.IsAdmin {
		t.Fatal("local operator login failed")
	}
	if got := h.request("GET", "/api/settings", token, "").Code; got != 200 {
		t.Fatalf("operator settings = %d", got)
	}
}

func TestSSOStreamRevocation(t *testing.T) {
	for _, reason := range []string{"logout", "expiry", "disabled", "unbound", "changed", "lost", "watchdog"} {
		t.Run(reason, func(t *testing.T) {
			h := newSSOHarness(t)
			service := h.server.ssoService()
			if reason == "watchdog" {
				service.activations.pollInterval = 100 * time.Millisecond
			}
			if reason == "expiry" {
				service.sessions.lifetime = 600 * time.Millisecond
			}
			token, err := h.loginWithMutate()
			if err != nil {
				t.Fatal(err)
			}
			terminal := newTerminalSession(nil)
			terminal.id, terminal.kind, terminal.claudeAccountSource, terminal.claudeAccountID = "own", "claude-login", "managed", ssoTestAccountA
			h.server.terminals.sessions = map[string]*terminalSession{"own": terminal}
			dial := func(token, path string) (*websocket.Conn, int) {
				t.Helper()
				request := httptest.NewRequest("GET", h.app.URL, nil)
				request.Header.Set("Origin", h.app.URL)
				request.AddCookie(&http.Cookie{Name: h.server.cookieName(), Value: h.server.session})
				if token != "" {
					request.AddCookie(&http.Cookie{Name: h.server.ssoCookieName(), Value: token})
				}
				ws, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.app.URL, "http")+path+"?connection=local", request.Header)
				if res == nil {
					t.Fatal("missing WebSocket handshake response")
				}
				res.Body.Close()
				if err != nil && res.StatusCode == 101 {
					t.Fatal("upgrade failed")
				}
				return ws, res.StatusCode
			}
			for _, path := range []string{"/api/terminals/foreign/stream", "/api/desktop-instances/" + ssoTestAccountB + "/vnc", "/api/audio", "/api/clipboard", "/api/desktop-instances/default/vnc"} {
				if _, status := dial("", path); status != 401 {
					t.Fatal("anonymous upgrade", status)
				}
				if _, status := dial(token, path); status != 403 {
					t.Fatal("unauthorized upgrade", status)
				}
			}
			ws, status := dial(token, "/api/terminals/own/stream")
			if status != 101 {
				t.Fatal("assigned login PTY upgrade", status)
			}
			defer ws.Close()
			if reason == "logout" && h.request("POST", "/api/sso/logout", token, "{}").Code != 200 {
				t.Fatal("logout failed")
			}
			want := 401
			if reason != "logout" && reason != "expiry" {
				want = 403
				resolver := h.server.mailCtl.bindingResolver.(*fakeBindingResolver)
				email := "alice@singularity-x.ai"
				resolver.set(email, mailBindingResolution{SSOEmail: email, Activated: reason == "changed", ClaudeEmail: "new@example.com", Reason: reason})
				if reason == "lost" {
					resolver.setError(context.DeadlineExceeded)
					if r := h.request("POST", "/api/sso/refresh-binding", token, "{}"); r.Code != 200 || !strings.Contains(r.Body, `"activated":true`) {
						t.Fatal("first failure closed terminal authorization")
					}
					if _, status := dial(token, "/api/terminals/foreign/stream"); status != 403 {
						t.Fatal("foreign terminal admitted during grace")
					}
					session, _ := service.sessions.get(token)
					if session.binding == nil || session.binding.Err() != nil {
						t.Fatal("terminal epoch canceled")
					}
				}
				if reason != "watchdog" && h.request("POST", "/api/sso/refresh-binding", token, "{}").Code != 200 {
					t.Fatal("refresh failed")
				}
			}
			ws.SetReadDeadline(time.Now().Add(6 * time.Second))
			for {
				_, _, err := ws.ReadMessage()
				if err == nil {
					continue
				}
				if e, ok := err.(net.Error); ok && e.Timeout() {
					t.Fatal("open stream survived revocation")
				}
				break
			}
			if _, status := dial(token, "/api/terminals/own/stream"); status != want {
				t.Fatalf("launcher bypass after %s", reason)
			}
		})
	}
}

func TestSSOScopedAccountPollingAndDefault(t *testing.T) {
	h := newSSOHarness(t)
	token, err := h.loginWithMutate()
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", h.app.URL, nil)
	r.AddCookie(&http.Cookie{Name: h.server.ssoCookieName(), Value: token})
	emp, _ := h.server.ssoEmployeeSession(r)
	r = r.WithContext(context.WithValue(r.Context(), ssoEmployeeKey{}, emp))
	panel, targets, err := h.server.claudePanelView(r.Context())
	if err != nil || len(targets.Accounts) != 1 || targets.Accounts[0].ID != ssoTestAccountA {
		t.Fatal("account polling includes other employees")
	}
	if panel.Scheduling != (claudeScheduling{}) {
		t.Fatal("employee panel exposes global scheduling")
	}
	for _, ctx := range []context.Context{context.Background()} {
		panel, _, err := h.server.claudePanelView(ctx)
		if err != nil || panel.Scheduling != (claudeScheduling{}).defaults() {
			t.Fatal("operator panel missing global scheduling")
		}
	}
	targets.PendingLogin = ssoTestAccountB
	if emp.accountList(targets).PendingLogin != "" {
		t.Fatal("foreign pending login poll")
	}
	for _, org := range []string{"assigned", "foreign"} {
		a := claudeAccount{ID: ssoTestAccountA, Source: "managed", Email: "member@example.test", Organization: "assigned"}
		panel := claudePanel{Accounts: []claudePanelAccount{{claudeAccount: a}}, Detected: &claudeDetected{Email: a.Email, Organization: org, Identity: claudeIdentityHash(a.Email, org)}}
		h.server.filterClaudePanelForEmployee(r, &panel)
		if (panel.Detected != nil) != (org == "assigned") {
			t.Fatal("incorrect default disclosure")
		}
	}
}
