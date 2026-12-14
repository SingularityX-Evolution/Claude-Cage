package workbench

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/managedproxy"
)

func TestMailOpenLinkUsesOnlyThePreparedAccountRoute(t *testing.T) {
	s := testServer(t)
	accountID := strings.Repeat("a", 24)
	store, err := managedproxy.Load(s.profile)
	if err != nil {
		t.Fatal(err)
	}
	node := store.Selected
	account := claudeAccount{ID: accountID, Source: "managed", Status: "signed_out", ProxyNodeID: node,
		Environment: &accountEnvironment{Timezone: "Asia/Kuala_Lumpur", Language: "ms-MY", RequireProxy: true}}
	list := claudeAccountList{Accounts: []claudeAccount{account}}
	writeAccounts := func() {
		t.Helper()
		if err := writePrivate(filepath.Join(s.profile, "claude-accounts.json"), list); err != nil {
			t.Fatal(err)
		}
	}
	writeAccounts()
	const address = "https://claude.ai/magic-link#fixture"
	dir := filepath.Join(s.profile, mailMessageDirName, mailMessagesDirName, accountID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test-login.eml"), []byte("Content-Type: text/html\r\n\r\n<a href=\""+address+"\">Sign in</a>"), 0600); err != nil {
		t.Fatal(err)
	}

	var opens atomic.Int32
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opens.Add(1)
		var input map[string]string
		if r.Method != "POST" || r.URL.Path != "/mail-open" || json.NewDecoder(r.Body).Decode(&input) != nil ||
			input["account"] != accountID || input["route"] != accountID || input["language"] != "ms-MY" || input["url"] != address {
			t.Error("unexpected mail-open request")
		}
		jsonReply(w, map[string]any{"id": "mail-tab", "login": true, "incognito": false, "title": "账号授权", "url": address})
	}))
	defer guest.Close()
	s.browserControl = localBrowserClient(t, s.lifetimeContext(), guest)
	defer s.browserControl.close()
	path := "/api/mail/accounts/" + accountID + "/messages/test-login/open-link"
	body := `{"url":"` + address + `"}`
	post := func() *httptest.ResponseRecorder { return request(s, "POST", path, s.origin, body, true) }
	if got := post(); got.Code != 409 || !strings.Contains(got.Body.String(), "请先启动工作环境") {
		t.Fatalf("stopped environment: %d %s", got.Code, got.Body)
	}
	s.ready = true
	s.op.Lock()
	busy := post()
	s.op.Unlock()
	if busy.Code != 409 || !strings.Contains(busy.Body.String(), "稍后重试") {
		t.Fatalf("busy operation: %d %s", busy.Code, busy.Body)
	}
	if got := post(); got.Code != 409 || opens.Load() != 0 {
		t.Fatal("missing gate allowed a fallback to the shared browser")
	}
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("id", accountID)
	r.SetPathValue("message", "test-login")
	w := httptest.NewRecorder()
	recipient := "fixture@example.com"
	inbox := s.mailController().messages.forRecipient(recipient)
	if _, err := inbox.writeOriginal(accountID, "test-login", []byte("To: "+recipient+"\r\nContent-Type: text/html\r\n\r\n<a href=\""+address+"\">Sign in</a>")); err != nil {
		t.Fatal(err)
	}
	s.mailOpenLink(w, r.WithContext(context.WithValue(r.Context(), ssoEmployeeKey{}, ssoSession{Accounts: map[string]string{accountID: recipient}})))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "独立浏览器") || opens.Load() != 0 {
		t.Fatal("employee without an isolated desktop reached the operator browser")
	}

	// Exercise both gate operations and an already established account tunnel.
	// Keep socket paths short enough for sockaddr_un on macOS and Linux.
	sockets, err := os.MkdirTemp("", "cg-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockets)
	serve := func(name string, handler http.HandlerFunc) string {
		t.Helper()
		path := filepath.Join(sockets, name)
		listener, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: handler}
		go server.Serve(listener)
		t.Cleanup(func() { server.Close() })
		return path
	}
	control := serve("g", func(w http.ResponseWriter, r *http.Request) {
		var command struct{ Action, Node string }
		if json.NewDecoder(r.Body).Decode(&command) != nil || command.Action != "account-node" || command.Node != node {
			t.Error("wrong account node prepared")
		}
		jsonReply(w, cage.GateStatus{Policy: cage.SafetyPolicyVersion, RunID: "test"})
	})
	var checks atomic.Int32
	serve("n-"+node, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "HEAD" || r.URL.Path != "/ready" {
			t.Error("unexpected node readiness request")
		}
		checks.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	if err := writePrivate(filepath.Join(s.instanceDir(), "cage-gate.json"), map[string]string{
		"socket": control, "token": strings.Repeat("a", 64), "run_id": "test",
	}); err != nil {
		t.Fatal(err)
	}
	s.accountNetworks.links = map[string]*accountNetworkLink{accountID: {node: node, done: make(chan struct{})}}
	for _, profile := range []bool{false, true} {
		list.Accounts[0].BrowserProfile = profile
		if profile {
			list.Accounts[0].DesktopInstanceID = accountID
		}
		writeAccounts()
		got := post()
		var result mailOpenResult
		if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &result) != nil || !result.Opened || result.DesktopInstanceID != "" ||
			result.Tab == nil || *result.Tab != (mailBrowserTab{ID: "mail-tab", Kind: "web", Login: true, Title: "账号授权"}) ||
			strings.Contains(got.Body.String(), "#fixture") {
			t.Fatalf("operator mail result with browser_profile=%v: %d %s", profile, got.Code, got.Body)
		}
	}
	if opens.Load() != 2 || checks.Load() != 2 {
		t.Fatal("each tab must be admitted through the selected node")
	}
}
