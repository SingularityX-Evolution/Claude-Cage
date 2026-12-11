package workbench

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rawTestOriginal(to, subject string) []byte {
	return []byte("From: test-sender@example.com\r\n" +
		"To: " + to + "\r\n" +
		"Subject: " + subject + "\r\n" +
		"Date: Thu, 11 Dec 2026 08:00:00 +0800\r\n" +
		"Message-ID: <auto-sync-test@feishu.cn>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"https://example.com/cage-pilot/AUTO-0001\r\n")
}

func rawTestDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestMailWatchClientFetchesTaskBoundOriginal(t *testing.T) {
	data := rawTestOriginal("test-recipient@example.com", "auto sync")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tasks/task-1/original" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer service-token" {
			t.Fatalf("bearer missing: %q", got)
		}
		w.Header().Set("Content-Type", "message/rfc822")
		w.Header().Set("X-Cage-Original-Sha256", rawTestDigest(data))
		w.Header().Set("X-Cage-Original-Recipient", "test-recipient@example.com")
		w.Header().Set("X-Cage-Original-Folder", "INBOX")
		w.Header().Set("X-Cage-Original-Size", fmt.Sprintf("%d", len(data)))
		_, _ = w.Write(data)
	}))
	defer server.Close()
	client := newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "service-token"})
	original, err := client.Original(t.Context(), "task-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(original.Data) != string(data) || original.SHA256 != rawTestDigest(data) ||
		original.Recipient != "test-recipient@example.com" || original.Folder != "INBOX" {
		t.Fatalf("original: %+v", original)
	}
}

func TestMailWatchClientRejectsUnsafeOriginalResponses(t *testing.T) {
	data := rawTestOriginal("test-recipient@example.com", "auto sync")
	good := rawTestDigest(data)
	base := map[string]string{
		"Content-Type":              "message/rfc822",
		"X-Cage-Original-Sha256":    good,
		"X-Cage-Original-Recipient": "test-recipient@example.com",
		"X-Cage-Original-Folder":    "INBOX",
		"X-Cage-Original-Size":      fmt.Sprintf("%d", len(data)),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tasks/redirect/original" {
			http.Redirect(w, r, "https://other.example/original", http.StatusFound)
			return
		}
		values := map[string]string{}
		for key, value := range base {
			values[key] = value
		}
		switch r.URL.Path {
		case "/v1/tasks/sha/original":
			values["X-Cage-Original-Sha256"] = strings.Repeat("0", 64)
		case "/v1/tasks/type/original":
			values["Content-Type"] = "text/html"
		case "/v1/tasks/recipient/original":
			values["X-Cage-Original-Recipient"] = "not-an-address"
		case "/v1/tasks/folder/original":
			values["X-Cage-Original-Folder"] = "TRASH"
		default:
			w.WriteHeader(http.StatusOK)
		}
		for key, value := range values {
			w.Header().Set(key, value)
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	client := newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "token"})
	for _, id := range []string{"sha", "type", "recipient", "folder"} {
		if _, err := client.Original(t.Context(), id); !errors.Is(err, errMailOriginalInvalid) {
			t.Fatalf("%s: unsafe original accepted: %v", id, err)
		}
	}
	if _, err := client.Original(t.Context(), "redirect"); err == nil {
		t.Fatal("redirected original accepted")
	}
}

func TestMailWatchClientOriginalErrorKinds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "unauthorized"):
			w.WriteHeader(http.StatusUnauthorized)
		case strings.Contains(r.URL.Path, "forbidden"):
			w.WriteHeader(http.StatusForbidden)
		case strings.Contains(r.URL.Path, "unavailable"):
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.Contains(r.URL.Path, "notready"):
			w.WriteHeader(http.StatusConflict)
		case strings.Contains(r.URL.Path, "missing"):
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "token"})
	cases := map[string]error{
		"unauthorized": errMailWatchUnauthorized,
		"forbidden":    errMailOriginalForbidden,
		"unavailable":  errMailWatchUnavailable,
	}
	for name, want := range cases {
		if _, err := client.Original(t.Context(), name); !errors.Is(err, want) {
			t.Fatalf("%s: got %v want %v", name, err, want)
		}
	}
	if _, err := client.Original(t.Context(), "notready"); mailWatchStatus(err) != http.StatusConflict {
		t.Fatalf("conflict status lost: %v", err)
	}
	if _, err := client.Original(t.Context(), "missing"); mailWatchStatus(err) != http.StatusNotFound {
		t.Fatalf("missing status lost: %v", err)
	}
}

func TestMailWatchClientOriginalSizeLimit(t *testing.T) {
	old := mailOriginalMaxBytes
	mailOriginalMaxBytes = 64
	defer func() { mailOriginalMaxBytes = old }()
	data := rawTestOriginal("test-recipient@example.com", strings.Repeat("x", 200))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "message/rfc822")
		w.Header().Set("X-Cage-Original-Sha256", rawTestDigest(data))
		w.Header().Set("X-Cage-Original-Recipient", "test-recipient@example.com")
		w.Header().Set("X-Cage-Original-Folder", "INBOX")
		_, _ = w.Write(data)
	}))
	defer server.Close()
	client := newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "token"})
	if _, err := client.Original(t.Context(), "task-1"); !errors.Is(err, errMailOriginalTooLarge) {
		t.Fatalf("oversized original accepted: %v", err)
	}
}

func originalSyncFixture(t *testing.T) (time.Time, string, []byte, string) {
	t.Helper()
	started := time.Unix(1700000000, 0)
	data := rawTestOriginal("test-recipient@example.com", "Cage 自动同步测试")
	return started, strings.Repeat("a", 24), data, rawTestDigest(data)
}

func receiveTask(t *testing.T, store *mailTaskStore, service *fakeMailWatch, folder string) {
	t.Helper()
	service.mu.Lock()
	service.task.Status = "mail_received"
	service.task.Folder = folder
	service.mu.Unlock()
	store.pollOnce(context.Background())
}

func TestMailOriginalSyncWritesPrivateFileOnce(t *testing.T) {
	started, account, data, digest := originalSyncFixture(t)
	service := newFakeMailWatch(started)
	service.originalErr = nil
	service.original = mailOriginal{Data: data, SHA256: digest, Recipient: "test-recipient@example.com", Folder: "INBOX"}
	store := newMailTaskStore(t.TempDir(), service)
	store.now = func() time.Time { return started }
	if _, err := store.create(context.Background(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	receiveTask(t, store, service, "INBOX")
	state, ok := store.state(account)
	if !ok || state.Status != "mail_received" || !state.OriginalSynced || state.OriginalError != "" {
		t.Fatalf("sync state: %+v", state)
	}
	path := filepath.Join(store.messages.root, account, digest+".eml")
	info, err := os.Stat(path)
	if err != nil || info.Size() != int64(len(data)) || info.Mode().Perm() != 0o600 {
		t.Fatalf("managed copy: %v %+v", err, info)
	}
	service.mu.Lock()
	first := service.originals
	service.mu.Unlock()
	store.pollOnce(context.Background())
	service.mu.Lock()
	second := service.originals
	service.mu.Unlock()
	if second != first {
		t.Fatalf("synced task fetched again: %d -> %d", first, second)
	}
	// A duplicate delivery or retry with the same bytes stays idempotent.
	store.mu.Lock()
	task := store.tasks[account]
	task.Sync = ""
	task.OriginalID = ""
	store.tasks[account] = task
	store.mu.Unlock()
	store.pollOnce(context.Background())
	state, _ = store.state(account)
	if !state.OriginalSynced {
		t.Fatalf("idempotent retry lost sync state: %+v", state)
	}
	entries, err := os.ReadDir(filepath.Join(store.messages.root, account))
	if err != nil || len(entries) != 1 {
		t.Fatalf("duplicate copies: %v %d", err, len(entries))
	}
}

func TestMailOriginalSyncKeepsArrivalOnPermanentFailure(t *testing.T) {
	for name, testCase := range map[string]struct {
		err  error
		kind string
	}{
		"unauthorized": {errMailWatchUnauthorized, "unauthorized"},
		"forbidden":    {errMailOriginalForbidden, "forbidden"},
		"invalid":      {errMailOriginalInvalid, "invalid"},
		"too large":    {errMailOriginalTooLarge, "too_large"},
	} {
		t.Run(name, func(t *testing.T) {
			started, account, _, _ := originalSyncFixture(t)
			service := newFakeMailWatch(started)
			service.originalErr = testCase.err
			store := newMailTaskStore(t.TempDir(), service)
			store.now = func() time.Time { return started }
			if _, err := store.create(context.Background(), account, "test-recipient@example.com", false); err != nil {
				t.Fatal(err)
			}
			receiveTask(t, store, service, "INBOX")
			state, _ := store.state(account)
			if state.Status != "mail_received" || state.Folder != "INBOX" ||
				state.OriginalSynced || state.OriginalErrorKind != testCase.kind ||
				!state.OriginalRetryable || state.OriginalError == "" {
				t.Fatalf("failure state: %+v", state)
			}
			service.mu.Lock()
			before := service.originals
			service.mu.Unlock()
			store.pollOnce(context.Background())
			service.mu.Lock()
			after := service.originals
			service.mu.Unlock()
			if after != before {
				t.Fatalf("permanent failure retried automatically: %d -> %d", before, after)
			}
		})
	}
}

func TestMailOriginalSyncBacksOffTransientFailures(t *testing.T) {
	started, account, data, digest := originalSyncFixture(t)
	service := newFakeMailWatch(started)
	service.originalErr = errMailWatchUnavailable
	store := newMailTaskStore(t.TempDir(), service)
	now := started
	store.now = func() time.Time { return now }
	if _, err := store.create(context.Background(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	receiveTask(t, store, service, "INBOX")
	state, _ := store.state(account)
	if state.Status != "mail_received" || state.OriginalSynced || state.OriginalErrorKind != "unavailable" || state.OriginalRetryable {
		t.Fatalf("transient state: %+v", state)
	}
	service.mu.Lock()
	afterFirst := service.originals
	service.mu.Unlock()
	now = now.Add(2 * time.Second)
	store.pollOnce(context.Background())
	service.mu.Lock()
	afterEarly := service.originals
	service.mu.Unlock()
	if afterEarly != afterFirst {
		t.Fatal("backoff was not honored")
	}
	now = now.Add(10 * time.Second)
	service.mu.Lock()
	service.originalErr = nil
	service.original = mailOriginal{Data: data, SHA256: digest, Recipient: "test-recipient@example.com", Folder: "INBOX"}
	service.mu.Unlock()
	store.pollOnce(context.Background())
	state, _ = store.state(account)
	if !state.OriginalSynced || state.OriginalError != "" {
		t.Fatalf("retry did not recover: %+v", state)
	}
}

func TestMailOriginalSyncRecoversAfterRestart(t *testing.T) {
	started, account, data, digest := originalSyncFixture(t)
	profile := t.TempDir()
	service := newFakeMailWatch(started)
	service.originalErr = errMailWatchUnavailable
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return started }
	if _, err := store.create(context.Background(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	receiveTask(t, store, service, "INBOX")
	state, _ := store.state(account)
	if state.OriginalSynced || state.OriginalErrorKind != "unavailable" {
		t.Fatalf("pre-restart state: %+v", state)
	}
	service.mu.Lock()
	service.originalErr = nil
	service.original = mailOriginal{Data: data, SHA256: digest, Recipient: "test-recipient@example.com", Folder: "INBOX"}
	service.mu.Unlock()
	now := started.Add(time.Minute)
	reloaded := newMailTaskStore(profile, service)
	reloaded.now = func() time.Time { return now }
	reloaded.pollOnce(context.Background())
	state, _ = reloaded.state(account)
	if state.Status != "mail_received" || !state.OriginalSynced {
		t.Fatalf("restart did not resume sync: %+v", state)
	}
	if _, err := os.Stat(filepath.Join(profile, "mail", "messages", account, digest+".eml")); err != nil {
		t.Fatal(err)
	}
}

func TestMailOriginalSyncRejectsRecipientMismatch(t *testing.T) {
	started, account, _, _ := originalSyncFixture(t)
	wrong := rawTestOriginal("other@example.com", "Cage 自动同步测试")
	service := newFakeMailWatch(started)
	service.originalErr = nil
	service.original = mailOriginal{Data: wrong, SHA256: rawTestDigest(wrong), Recipient: "test-recipient@example.com", Folder: "INBOX"}
	store := newMailTaskStore(t.TempDir(), service)
	store.now = func() time.Time { return started }
	if _, err := store.create(context.Background(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	receiveTask(t, store, service, "INBOX")
	state, _ := store.state(account)
	if state.OriginalSynced || state.OriginalErrorKind != "invalid" {
		t.Fatalf("mismatched body accepted: %+v", state)
	}
	if _, err := os.Stat(filepath.Join(store.messages.root, account)); !os.IsNotExist(err) {
		t.Fatalf("rejected original was written: %v", err)
	}
}

func TestMailHTTPRetrySyncCompletesAndListsTheRealMessage(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	started := testTime()
	service := newFakeMailWatch(started)
	service.task.Status = "mail_received"
	service.task.Folder = "INBOX"
	service.originalErr = errMailOriginalForbidden
	tasks := newMailTaskStore(s.profile, service)
	tasks.now = func() time.Time { return started }
	s.mailCtl = &mailController{
		configured: true, service: service, tasks: tasks,
		identities: map[string]string{account: "test-recipient@example.com"},
		messages:   newMailMessageStore(s.profile),
	}
	if _, err := tasks.create(context.Background(), account, "test-recipient@example.com", true); err != nil {
		t.Fatal(err)
	}
	tasks.pollOnce(context.Background())
	response := request(s, "GET", "/api/mail", "", "", true)
	if response.Code != http.StatusOK {
		t.Fatalf("state: %d %s", response.Code, response.Body.String())
	}
	stateBody := response.Body.String()
	for _, secret := range []string{"service-token", "LOCAL_MAIL_WATCH", "https://mail.example.com", "X-Cage-Original"} {
		if strings.Contains(stateBody, secret) {
			t.Fatalf("state leaked %q", secret)
		}
	}
	var view mailStateView
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Accounts) != 1 || view.Accounts[0].Task == nil ||
		view.Accounts[0].Task.Status != "mail_received" ||
		view.Accounts[0].Task.OriginalErrorKind != "forbidden" ||
		!view.Accounts[0].Task.OriginalRetryable {
		t.Fatalf("failed sync state: %+v", view)
	}
	data := rawTestOriginal("test-recipient@example.com", "Cage 自动同步测试")
	service.mu.Lock()
	service.originalErr = nil
	service.original = mailOriginal{Data: data, SHA256: rawTestDigest(data), Recipient: "test-recipient@example.com", Folder: "INBOX"}
	service.mu.Unlock()
	response = request(s, "POST", "/api/mail/accounts/"+account+"/sync", s.origin, `{}`, true)
	if response.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", response.Code, response.Body.String())
	}
	var task mailTaskState
	if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil || !task.OriginalSynced || task.OriginalError != "" {
		t.Fatalf("retry state: %+v %v", task, err)
	}
	response = request(s, "GET", "/api/mail", "", "", true)
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	messages := view.Accounts[0].Messages
	if len(messages) != 1 || messages[0].Test || messages[0].Subject != "Cage 自动同步测试" ||
		messages[0].From.Address != "test-sender@example.com" ||
		len(messages[0].To) != 1 || messages[0].To[0].Address != "test-recipient@example.com" {
		t.Fatalf("synced message list: %+v", messages)
	}
}

func TestMailMockEndToEndAutoSyncThroughRealClient(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	data := rawTestOriginal("test-recipient@example.com", "Cage 端到端自动同步")
	digest := rawTestDigest(data)
	var taskID = "mock-task-1"
	originalFetches := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer service-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/test-tasks":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"mock-task-1","recipient":"test-recipient@example.com","started":1700000000000,"expires":1700000300000,"status":"pending","folder":""}`))
		case "/v1/tasks/" + taskID:
			_, _ = w.Write([]byte(`{"id":"mock-task-1","recipient":"test-recipient@example.com","started":1700000000000,"expires":1700000300000,"status":"mail_received","folder":"INBOX"}`))
		case "/v1/tasks/" + taskID + "/original":
			originalFetches++
			w.Header().Set("Content-Type", "message/rfc822")
			w.Header().Set("X-Cage-Original-Sha256", digest)
			w.Header().Set("X-Cage-Original-Recipient", "test-recipient@example.com")
			w.Header().Set("X-Cage-Original-Folder", "INBOX")
			w.Header().Set("X-Cage-Original-Size", fmt.Sprintf("%d", len(data)))
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	service := newMailWatchClient(mailWatchConfig{baseURL: fake.URL, token: "service-token"})
	tasks := newMailTaskStore(s.profile, service)
	tasks.now = func() time.Time { return testTime() }
	s.mailCtl = &mailController{
		configured: true, service: service, tasks: tasks,
		identities:   map[string]string{account: "test-recipient@example.com"},
		testAccounts: map[string]bool{account: true}, testEntry: true,
		messages: newMailMessageStore(s.profile),
	}
	response := request(s, "POST", "/api/mail/test-tasks", s.origin, `{"account_id":"`+account+`"}`, true)
	if response.Code != http.StatusCreated {
		t.Fatalf("test task create: %d %s", response.Code, response.Body.String())
	}
	tasks.pollOnce(context.Background())
	response = request(s, "GET", "/api/mail", "", "", true)
	body := response.Body.String()
	for _, secret := range []string{"service-token", fake.URL, "X-Cage-Original"} {
		if strings.Contains(body, secret) {
			t.Fatalf("state leaked %q", secret)
		}
	}
	var view mailStateView
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Accounts) != 1 || view.Accounts[0].Task == nil || !view.Accounts[0].Task.OriginalSynced ||
		len(view.Accounts[0].Messages) != 1 {
		t.Fatalf("mock end-to-end state: %+v", view)
	}
	message := view.Accounts[0].Messages[0]
	if message.Test || message.Subject != "Cage 端到端自动同步" || message.From.Address != "test-sender@example.com" {
		t.Fatalf("mock end-to-end message: %+v", message)
	}
	info, err := os.Stat(filepath.Join(s.profile, "mail", "messages", account, digest+".eml"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("managed file: %v %+v", err, info)
	}
	tasks.pollOnce(context.Background())
	if originalFetches != 1 {
		t.Fatalf("terminal task refetched original: %d", originalFetches)
	}
}
