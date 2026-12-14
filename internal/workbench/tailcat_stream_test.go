package workbench

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeTailcatTestCreds(t *testing.T, dir string) (keyFile, addrFile string) {
	t.Helper()
	keyFile = filepath.Join(dir, "client.private.json")
	addrFile = filepath.Join(dir, "mac-address.txt")
	if err := os.WriteFile(keyFile, []byte(`{"Private":"privkey:`+strings.Repeat("ab", 32)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(addrFile, []byte("tcTestPeerAddress1234567890abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return keyFile, addrFile
}

func TestTailcatPrivateServicesBypassPoisonedProxyAndFailClosed(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")

	var mailHits, clashHits, mailDials atomic.Int32
	mailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mailHits.Add(1)
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"service":"running"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mailSrv.Close()

	clashSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clashHits.Add(1)
		w.Header().Set("Content-Type", "text/yaml")
		_, _ = w.Write([]byte("proxies:\n  - name: MY-Test\n    type: ss\n    server: 1.2.3.4\n    port: 443\n    cipher: aes-128-gcm\n    password: test\n"))
	}))
	defer clashSrv.Close()

	credDir := t.TempDir()
	keyFile, addrFile := writeTailcatTestCreds(t, credDir)

	s := testServer(t)
	s.envLookup = func(key string) (string, bool) {
		switch key {
		case "CAGE_TAILCAT_KEY_FILE":
			return keyFile, true
		case "CAGE_TAILCAT_ADDRESS_FILE":
			return addrFile, true
		case mailWatchBaseURLEnv:
			return "http://" + mailTailcatName, true
		case mailWatchTokenEnv:
			return "tailcat-test-token", true
		default:
			return "", false
		}
	}
	s.tailcatDial = func(ctx context.Context, name, remotePort string) (net.Conn, error) {
		var d net.Dialer
		switch {
		case name == mailTailcatName && remotePort == tailcatMailRemotePort:
			mailDials.Add(1)
			return d.DialContext(ctx, "tcp", mailSrv.Listener.Addr().String())
		case name == clashTailcatName && remotePort == tailcatClashRemotePort:
			return d.DialContext(ctx, "tcp", clashSrv.Listener.Addr().String())
		default:
			return nil, fmt.Errorf("unexpected dial %s:%s", name, remotePort)
		}
	}

	// 1. MailWatch private domain resolves over tailcat transport, ignoring poisoned proxy.
	ctl := s.mailController()
	if !ctl.configured || !ctl.realtime || ctl.configErr != "" {
		t.Fatalf("mailController not ready for tailcat: configured=%v realtime=%v err=%q", ctl.configured, ctl.realtime, ctl.configErr)
	}
	transport := ctl.service.(*mailWatchClient).http.Transport.(*http.Transport)
	if transport.DisableKeepAlives || transport.MaxIdleConnsPerHost < 4 || transport.IdleConnTimeout != 90*time.Second {
		t.Fatal("unexpected private pool settings")
	}
	for range 8 {
		if err := ctl.service.Health(t.Context()); err != nil {
			t.Fatal("health failed under poisoned proxy")
		}
	}
	if mailHits.Load() != 8 || mailDials.Load() != 1 {
		t.Fatalf("health requests=%d dials=%d", mailHits.Load(), mailDials.Load())
	}

	// 2. Clash subscription private domain resolves over tailcat transport (18444), ignoring poisoned proxy.
	data, _, err := s.downloadSubscription(t.Context(), "http://"+clashTailcatName+"/sub.yaml", true)
	if err != nil {
		t.Fatalf("clashsub.mini.tailcat download failed under poisoned proxy: %v", err)
	}
	if !strings.Contains(string(data), "MY-Test") || clashHits.Load() != 1 {
		t.Fatalf("unexpected clash payload or hits (%d): %s", clashHits.Load(), string(data))
	}

	// 3. Fail-closed checks: wrong private hostname, port, credentials, and bad permissions rejected.
	if _, _, err := s.downloadSubscription(t.Context(), "http://"+mailTailcatName+"/sub.yaml", true); err == nil {
		t.Fatal("clash download accepted mail private host")
	}
	if _, _, err := s.downloadSubscription(t.Context(), "http://"+clashTailcatName+":18444/sub.yaml", true); err == nil {
		t.Fatal("private host with explicit port accepted")
	}
	if runtime.GOOS != "windows" {
		badKey := filepath.Join(credDir, "world-readable.json")
		if err := os.WriteFile(badKey, []byte(`{"k":1}`), 0o644); err != nil {
			t.Fatal(err)
		}
		bad := privateServices{mail: mailTailcatName, clash: clashTailcatName, key: badKey, address: addrFile}
		if _, err := bad.validateCredentials(); err == nil {
			t.Fatal("0644 Tailcat key file was accepted")
		}
	}
	if u, _ := url.Parse("http://other.mini.tailcat"); s.privateServices().endpoint(u, mailTailcatName) {
		t.Fatal("mismatched tailcat endpoint accepted")
	}
}

func TestMailStreamBackfillRealtimeAndRestartPersistence(t *testing.T) {
	profile := t.TempDir()
	accountID := strings.Repeat("b", 24)
	recipient := "wang.hao@nadiguamusang.com"
	raw1 := rawTestOriginal(recipient, "Claude historical login #1")
	raw2 := rawTestOriginal(recipient, "Claude realtime login #2")
	sha1 := rawTestDigest(raw1)
	sha2 := rawTestDigest(raw2)

	var mu sync.Mutex
	events := []mailEvent{
		{Seq: 1, MessageID: sha1, Recipient: recipient, Folder: "INBOX", Subject: "Claude historical login #1", ReceivedAt: 1797000001000, SHA256: sha1, Size: int64(len(raw1))},
	}
	originals := map[string][]byte{sha1: raw1, sha2: raw2}
	failNextOriginal := false
	originalCalls := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer stream-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/mailbox/events":
			if !strings.EqualFold(r.URL.Query().Get("recipient"), recipient) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var after int64
			_, _ = fmt.Sscanf(r.URL.Query().Get("after_seq"), "%d", &after)
			out := []mailEvent{}
			last := after
			for _, ev := range events {
				if ev.Seq > after {
					out = append(out, ev)
					last = ev.Seq
				}
			}
			jsonReply(w, mailEventPage{Recipient: recipient, Events: out, NextSeq: last, HasMore: false})
		case strings.HasPrefix(r.URL.Path, "/v1/mailbox/messages/") && strings.HasSuffix(r.URL.Path, "/original"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/mailbox/messages/"), "/original")
			originalCalls[id]++
			if failNextOriginal {
				failNextOriginal = false
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			data, ok := originals[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "message/rfc822")
			w.Header().Set("X-Cage-Original-Sha256", id)
			w.Header().Set("X-Cage-Original-Recipient", recipient)
			w.Header().Set("X-Cage-Original-Folder", "INBOX")
			w.Header().Set("X-Cage-Original-Size", fmt.Sprintf("%d", len(data)))
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newMailWatchClient(mailWatchConfig{baseURL: srv.URL, token: "stream-token"})
	store := newMailMessageStore(profile)
	stream := newMailAccountStream(profile, accountID, recipient, client, store)

	// 1. Initial backfill fetches message #1 and writes 0600 .eml + cursor.
	if err := stream.syncAllCatchup(t.Context()); err != nil {
		t.Fatalf("initial backfill failed: %v", err)
	}
	msgs := store.forRecipient(recipient).list(accountID)
	if len(msgs) != 1 || msgs[0].ID != sha1 {
		t.Fatalf("unexpected backfilled messages: %+v", msgs)
	}
	emlPath := filepath.Join(profile, mailMessageDirName, mailMessagesDirName, mailboxPartition(recipient), accountID, sha1+".eml")
	info, err := os.Lstat(emlPath)
	if err != nil {
		t.Fatalf("eml missing: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 .eml, got %o", info.Mode().Perm())
	}

	// 2. Simulate service restart: new stream instance resumes from persisted cursor (last_seq=1).
	// Also simulate transient 503 on message #2: cursor must NOT advance until download succeeds.
	mu.Lock()
	events = append(events, mailEvent{Seq: 2, MessageID: sha2, Recipient: recipient, Folder: "INBOX", Subject: "Claude realtime login #2", ReceivedAt: 1797000002000, SHA256: sha2, Size: int64(len(raw2))})
	failNextOriginal = true
	mu.Unlock()

	restarted := newMailAccountStream(profile, accountID, recipient, client, store)
	if _, err := restarted.syncOnce(t.Context(), 0); err == nil {
		t.Fatal("expected transient 503 error on first attempt for msg #2")
	}
	if snap := restarted.snapshot(); snap.Status != "retrying" || snap.LastSeq != 1 {
		t.Fatalf("cursor advanced despite transient error: %+v", snap)
	}

	// 3. Retry succeeds, writes msg #2, advances cursor to 2, and never re-fetches msg #1.
	if _, err := restarted.syncOnce(t.Context(), 0); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if snap := restarted.snapshot(); snap.Status != "connected" || snap.LastSeq != 2 {
		t.Fatalf("unexpected status after recovery: %+v", snap)
	}
	msgs = store.forRecipient(recipient).list(accountID)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages after realtime sync, got %d", len(msgs))
	}
	mu.Lock()
	if originalCalls[sha1] != 1 {
		t.Fatalf("msg #1 re-downloaded across restart: %d", originalCalls[sha1])
	}
	mu.Unlock()
}

func TestMailCrossEmployeeIsolationReturns403AndHidesUnassigned(t *testing.T) {
	s := testServer(t)
	accA := strings.Repeat("a", 24)
	accB := strings.Repeat("b", 24)
	accTest := strings.Repeat("c", 24)

	list := claudeAccountList{Accounts: []claudeAccount{
		{ID: accA, Label: "Account A", Source: "managed", Status: "ready"},
		{ID: accB, Label: "Account B", Source: "managed", Status: "ready"},
		{ID: accTest, Label: "Test Account", Source: "managed", Status: "ready"},
	}}
	if err := writePrivate(filepath.Join(s.profile, "claude-accounts.json"), list); err != nil {
		t.Fatal(err)
	}
	identities := `{
		"version": 2,
		"accounts": {
			"` + accA + `": "alpha@nadiguamusang.com",
			"` + accB + `": "beta@nadiguamusang.com",
			"` + accTest + `": "test@nadiguamusang.com"
		},
		"test_accounts": ["` + accTest + `"],
		"employees": [
			{"subject": "sub-a", "email": "alice@example.com", "role": "employee", "accounts": [{"account_id": "` + accA + `", "mailbox": "alpha@nadiguamusang.com"}]},
			{"subject": "sub-b", "email": "bob@example.com", "role": "employee", "accounts": [{"account_id": "` + accB + `", "mailbox": "beta@nadiguamusang.com"}]}
		]
	}`
	if err := os.WriteFile(filepath.Join(s.profile, mailIdentityFileName), []byte(identities), 0o600); err != nil {
		t.Fatal(err)
	}
	rawA := rawTestOriginal("alpha@nadiguamusang.com", "Alpha Login")
	rawB := rawTestOriginal("beta@nadiguamusang.com", "Beta Login")
	shaA := rawTestDigest(rawA)
	shaB := rawTestDigest(rawB)
	msgStore := newMailMessageStore(s.profile)
	if _, err := msgStore.forRecipient("alpha@nadiguamusang.com").writeOriginal(accA, shaA, rawA); err != nil {
		t.Fatal(err)
	}
	if _, err := msgStore.forRecipient("beta@nadiguamusang.com").writeOriginal(accB, shaB, rawB); err != nil {
		t.Fatal(err)
	}

	s.envLookup = func(key string) (string, bool) {
		switch key {
		case mailWatchBaseURLEnv:
			return "http://127.0.0.1:19999", true
		case mailWatchTokenEnv:
			return "secret-watch-token-never-leak", true
		case mailTestEntryEnv:
			return "0", true
		default:
			return "", false
		}
	}

	sessionA := ssoSession{
		Subject:       "sub-a",
		Email:         "alice@example.com",
		EmailVerified: true,
		Accounts:      map[string]string{accA: "alpha@nadiguamusang.com"},
	}
	withA := func(r *http.Request) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), ssoEmployeeKey{}, sessionA))
	}

	// GET /api/mail for Employee A sees ONLY accA (never accB, never accTest, never token/URL).
	r := withA(httptest.NewRequest(http.MethodGet, "/api/mail", nil))
	w := httptest.NewRecorder()
	s.mailState(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/mail: %d %s", w.Code, w.Body.String())
	}
	bodyText := w.Body.String()
	if strings.Contains(bodyText, "beta@nadiguamusang.com") || strings.Contains(bodyText, "test@nadiguamusang.com") ||
		strings.Contains(bodyText, "secret-watch-token") || strings.Contains(bodyText, "127.0.0.1:19999") {
		t.Fatalf("mailState leaked foreign mailbox or server secret: %s", bodyText)
	}
	var view mailStateView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Realtime || len(view.Accounts) != 1 || view.Accounts[0].AccountID != accA || len(view.Accounts[0].Messages) != 1 {
		t.Fatalf("unexpected scoped mail view: %+v", view)
	}

	// Employee A reading Employee B's message -> 403.
	rB := withA(httptest.NewRequest(http.MethodGet, "/api/mail/accounts/"+accB+"/messages/"+shaB, nil))
	rB.SetPathValue("id", accB)
	rB.SetPathValue("message", shaB)
	wB := httptest.NewRecorder()
	s.mailAccountRoute(s.mailMessageDetail)(wB, rB)
	if wB.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-employee message detail, got %d", wB.Code)
	}

	// Employee A triggering sync on Employee B's account -> 403.
	rSyncB := withA(httptest.NewRequest(http.MethodPost, "/api/mail/accounts/"+accB+"/sync", strings.NewReader("{}")))
	rSyncB.SetPathValue("id", accB)
	wSyncB := httptest.NewRecorder()
	s.mailAccountRoute(s.mailRetrySync)(wSyncB, rSyncB)
	if wSyncB.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-employee sync, got %d", wSyncB.Code)
	}

	// Employee A reading own message -> 200.
	rA := withA(httptest.NewRequest(http.MethodGet, "/api/mail/accounts/"+accA+"/messages/"+shaA, nil))
	rA.SetPathValue("id", accA)
	rA.SetPathValue("message", shaA)
	wA := httptest.NewRecorder()
	s.mailAccountRoute(s.mailMessageDetail)(wA, rA)
	if wA.Code != http.StatusOK {
		t.Fatalf("expected 200 for own message detail, got %d %s", wA.Code, wA.Body.String())
	}
}
