package workbench

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMailWatchConfigRequiresTrustedServerValues(t *testing.T) {
	lookup := func(values map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) { value, ok := values[key]; return value, ok }
	}
	for name, values := range map[string]map[string]string{
		"missing base":    {mailWatchTokenEnv: "token"},
		"missing token":   {mailWatchBaseURLEnv: "https://mail.example.com"},
		"credentials":     {mailWatchBaseURLEnv: "https://user:pass@mail.example.com", mailWatchTokenEnv: "token"},
		"plain remote":    {mailWatchBaseURLEnv: "http://mail.example.com", mailWatchTokenEnv: "token"},
		"query":           {mailWatchBaseURLEnv: "https://mail.example.com/?a=b", mailWatchTokenEnv: "token"},
		"control in base": {mailWatchBaseURLEnv: "https://mail.example.com/a\x00b", mailWatchTokenEnv: "token"},
	} {
		if _, err := loadMailWatchConfig(lookup(values)); err == nil {
			t.Fatalf("%s: unsafe configuration accepted", name)
		}
	}
	config, err := loadMailWatchConfig(lookup(map[string]string{
		mailWatchBaseURLEnv: "https://mail.example.com/",
		mailWatchTokenEnv:   "  service-token  ",
	}))
	if err != nil || config.baseURL != "https://mail.example.com" || config.token != "service-token" {
		t.Fatalf("valid configuration rejected: %+v %v", config, err)
	}
	if _, err := loadMailWatchConfig(lookup(map[string]string{
		mailWatchBaseURLEnv: "http://127.0.0.1:19090",
		mailWatchTokenEnv:   "token",
	})); err != nil {
		t.Fatal("loopback test service should be allowed")
	}
}

func TestMailWatchClientLoopbackWithProxyEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	data := rawTestOriginal("test-recipient@example.com", "loopback")

	var mu sync.Mutex
	authorization := ""
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authorization = r.Header.Get("Authorization")
		requests++
		mu.Unlock()
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/v1/tasks":
			if r.Method != http.MethodPost {
				t.Errorf("create method %s", r.Method)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"task-1","recipient":"test-recipient@example.com","started":1000,"expires":301000,"status":"pending","folder":""}`))
		case "/v1/tasks/task-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"task-1","recipient":"test-recipient@example.com","started":1000,"expires":301000,"status":"mail_received","folder":"SPAM"}`))
		case "/v1/tasks/task-1/original":
			if r.Method != http.MethodGet {
				t.Errorf("original method %s", r.Method)
			}
			w.Header().Set("Content-Type", "message/rfc822")
			w.Header().Set("X-Cage-Original-Sha256", rawTestDigest(data))
			w.Header().Set("X-Cage-Original-Recipient", "test-recipient@example.com")
			w.Header().Set("X-Cage-Original-Folder", "SPAM")
			_, _ = w.Write(data)
		case "/v1/tasks/unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
		case "/v1/tasks/unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "service-token"})
	if err := client.Health(t.Context()); err != nil {
		t.Fatal(err)
	}
	created, err := client.CreateTask(t.Context(), "test-recipient@example.com")
	if err != nil || created.ID != "task-1" || created.Status != "pending" {
		t.Fatalf("create: %+v %v", created, err)
	}
	received, err := client.GetTask(t.Context(), "task-1")
	if err != nil || received.Status != "mail_received" || received.Folder != "SPAM" {
		t.Fatalf("get: %+v %v", received, err)
	}
	original, err := client.Original(t.Context(), received.ID)
	if err != nil || string(original.Data) != string(data) {
		t.Fatalf("original fetch: %v", err)
	}
	if _, err := client.GetTask(t.Context(), "unauthorized"); !errors.Is(err, errMailWatchUnauthorized) {
		t.Fatalf("401 not distinguished: %v", err)
	}
	if _, err := client.GetTask(t.Context(), "unavailable"); !errors.Is(err, errMailWatchUnavailable) {
		t.Fatalf("503 not distinguished: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if authorization != "Bearer service-token" {
		t.Fatalf("missing bearer authorization: %q", authorization)
	}
	if requests < 4 {
		t.Fatalf("unexpected request count %d", requests)
	}
}

func TestMailWatchClientRejectsRecipientMismatchAndRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("redirect target received a request")
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/tasks":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"task-1","recipient":"other@example.com","started":1000,"expires":301000,"status":"pending"}`))
		default:
			http.Redirect(w, r, target.URL, http.StatusFound)
		}
	}))
	defer server.Close()
	client := newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "token"})
	if _, err := client.CreateTask(t.Context(), "test-recipient@example.com"); err == nil {
		t.Fatal("mismatched recipient accepted")
	}
	if err := client.Health(t.Context()); err == nil {
		t.Fatal("redirected request accepted")
	}
}

func TestMailWatchTaskValidation(t *testing.T) {
	valid := []byte(`{"id":"task-1","recipient":"test-recipient@example.com","started":1000,"expires":301000,"status":"pending"}`)
	if _, err := decodeMailTask(valid, "test-recipient@example.com"); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"id":"../x","recipient":"test-recipient@example.com","started":1000,"expires":301000,"status":"pending"}`,
		`{"id":"task-1","recipient":"test-recipient@example.com","started":0,"expires":301000,"status":"pending"}`,
		`{"id":"task-1","recipient":"test-recipient@example.com","started":1000,"expires":301000,"status":"unknown"}`,
		`{"id":"task-1","recipient":"test-recipient@example.com","started":1000,"expires":301000,"status":"mail_received","folder":"Trash"}`,
	} {
		if _, err := decodeMailTask([]byte(body), ""); err == nil {
			t.Fatalf("invalid task accepted: %s", body)
		}
	}
}

func TestMailTestTaskBindingPollsThroughRealClient(t *testing.T) {
	var mu sync.Mutex
	status := "pending"
	gets := 0
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer service-token" {
			t.Errorf("missing bearer authorization: %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks":
			posts++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"should-not-exist","recipient":"test-recipient@example.com","started":1700000000000,"expires":1700000300000,"status":"pending"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/mini-task-9":
			gets++
			folder := ""
			if status == "mail_received" {
				folder = "INBOX"
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"mini-task-9","recipient":"test-recipient@example.com","started":1700000000000,"expires":1700000300000,"status":"` + status + `","folder":"` + folder + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	started := time.Unix(1700000000, 0)
	store := newMailTaskStore(t.TempDir(), newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "service-token"}))
	store.now = func() time.Time { return started }
	account := strings.Repeat("a", 24)
	if _, err := store.bindExisting(t.Context(), account, "mini-task-9", "test-recipient@example.com"); err != nil {
		t.Fatal(err)
	}
	if state, ok := store.state(account); !ok || state.Status != "pending" || !state.Test {
		t.Fatalf("bind state: %+v", state)
	}
	mu.Lock()
	status = "mail_received"
	mu.Unlock()
	store.pollOnce(t.Context())
	state, _ := store.state(account)
	if state.Status != "mail_received" || state.Folder != "INBOX" {
		t.Fatalf("real-client poll state: %+v", state)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 0 {
		t.Fatalf("binding used POST /v1/tasks: %d", posts)
	}
	if gets != 2 {
		t.Fatalf("binding and poll GET count: %d", gets)
	}
}

func TestMailWatchClientCreatesTestTaskAtTestEndpoint(t *testing.T) {
	var mu sync.Mutex
	path := ""
	auth := ""
	body := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		mu.Unlock()
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/test-tasks" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"test-1","recipient":"test-recipient@example.com","started":1700000000000,"expires":1700000300000,"status":"pending","folder":""}`))
	}))
	defer server.Close()
	client := newMailWatchClient(mailWatchConfig{baseURL: server.URL, token: "service-token"})
	task, err := client.CreateTestTask(t.Context(), "test-recipient@example.com")
	if err != nil || task.ID != "test-1" || task.Status != "pending" {
		t.Fatalf("test create: %+v %v", task, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if path != "/v1/test-tasks" || auth != "Bearer service-token" || body != `{"recipient":"test-recipient@example.com"}` {
		t.Fatalf("contract mismatch: path=%q auth=%q body=%q", path, auth, body)
	}
}

func TestBypassLoopbackProxy(t *testing.T) {
	poison := &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	proxy := bypassLoopbackProxy(http.ProxyURL(poison))
	for _, host := range []string{"127.0.0.1:18747", "localhost", "LOCALHOST:17779", "[::1]", "[::1]:18747", "sso.example.org"} {
		r := httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil)
		got, err := proxy(r)
		var want *url.URL
		if host == "sso.example.org" {
			want = poison
		}
		if got != want || err != nil {
			t.Errorf("%s: got %v, %v, want %v", host, got, err, want)
		}
	}
}
