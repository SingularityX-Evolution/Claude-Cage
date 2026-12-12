package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
)

func TestMailMessageFixtureRendersSanitizedCopy(t *testing.T) {
	profile := t.TempDir()
	account := strings.Repeat("a", 24)
	dir := filepath.Join(profile, mailMessageDirName, mailMessagesDirName, account)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/mail/test-cage-pilot.eml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test-cage-pilot.eml"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	store := newMailMessageStore(profile)
	messages := store.list(account)
	if len(messages) != 1 {
		t.Fatalf("message list: %+v", messages)
	}
	summary := messages[0]
	if !summary.Test || summary.From.Address != "test-sender@example.com" ||
		len(summary.To) != 1 || summary.To[0].Address != "test-recipient@example.com" ||
		!strings.Contains(summary.Subject, "Cage 联调测试") {
		t.Fatalf("fixture summary: %+v", summary)
	}
	message, err := store.read(account, "test-cage-pilot")
	if err != nil {
		t.Fatal(err)
	}
	for _, unsafe := range []string{"<script", "<style", "<img", "onerror", "javascript:"} {
		if strings.Contains(strings.ToLower(message.BodyHTML), unsafe) {
			t.Fatalf("unsafe markup survived: %s", unsafe)
		}
	}
	if !strings.Contains(message.BodyHTML, `href="https://example.com/cage-pilot/TEST-0001"`) ||
		!strings.Contains(message.BodyHTML, "data-mail-link") || !strings.Contains(message.BodyHTML, "TEST-0001") {
		t.Fatalf("safe link or body lost: %s", message.BodyHTML)
	}
	if len(message.Links) != 1 || message.Links[0] != "https://example.com/cage-pilot/TEST-0001" {
		t.Fatalf("links: %+v", message.Links)
	}
	if !strings.Contains(message.BodyText, "Cage 联调测试") {
		t.Fatalf("plain body: %q", message.BodyText)
	}
	other := strings.Repeat("b", 24)
	if messages := store.list(other); len(messages) != 0 {
		t.Fatal("messages crossed account directories")
	}
	if _, err := store.read(other, "test-cage-pilot"); err == nil {
		t.Fatal("another account read the fixture")
	}
}

func TestMailMessageStoreRejectsSymlinkAndPathTraversal(t *testing.T) {
	profile := t.TempDir()
	account := strings.Repeat("a", 24)
	dir := filepath.Join(profile, mailMessageDirName, mailMessagesDirName, account)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(profile, "outside.eml")
	if err := os.WriteFile(target, []byte("Subject: x\n\nbody"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "test-link.eml")); err != nil {
		t.Fatal(err)
	}
	store := newMailMessageStore(profile)
	if messages := store.list(account); len(messages) != 0 {
		t.Fatal("symlinked message listed")
	}
	if _, err := store.read(account, "test-link"); err == nil {
		t.Fatal("symlinked message read")
	}
	if _, err := store.read(account, "../outside"); err == nil {
		t.Fatal("path traversal accepted")
	}
}

func TestSafeMailWebURLRejectsActiveAndInternalTargets(t *testing.T) {
	for _, raw := range []string{
		"javascript:alert(1)",
		"file:///etc/passwd",
		"data:text/html,hello",
		"https://user:pass@example.com/",
		"http://localhost:8080/",
		"http://127.0.0.1/",
		"http://192.168.1.1/",
		"https://example.com/a b",
		"https://example.com/path\u007f",
		"https://example.com/path\u00a0text",
		"https://localhost./foo",
	} {
		if safeMailWebURL(raw) != "" {
			t.Fatalf("unsafe link accepted: %s", raw)
		}
	}
	if got := safeMailWebURL("https://example.com/cage-pilot/TEST-0001"); got != "https://example.com/cage-pilot/TEST-0001" {
		t.Fatalf("safe link rejected: %q", got)
	}
}

func TestMailSignInFragmentStaysInAccountBrowser(t *testing.T) {
	const fixture = "https://claude.ai/magic-link#fixture"
	body, links := sanitizeMailHTML(`<p><a href="`+fixture+`">Sign in</a></p>`, nil)
	for _, rendered := range []string{body, mailPlainHTML(fixture)} {
		if !strings.Contains(rendered, `href="#"`) || !strings.Contains(rendered, `data-mail-url="`+fixture+`"`) || strings.Contains(rendered, `href="`+fixture) {
			t.Fatal("sign-in action must route through Cage")
		}
	}
	if strings.Contains(diagnostics.Redact("open "+fixture+" https://example.test/path?demo=fixture"), "fixture") {
		t.Fatal("diagnostic output retained URL data")
	}
	if len(links) != 1 || links[0] != fixture || safeMailWebURL(fixture) != fixture {
		t.Fatal("original sign-in link not preserved")
	}
	for _, raw := range []string{
		"http://claude.ai/magic-link#fixture", "https://claude.ai:8443/magic-link#fixture",
		"https://claude.ai.example/magic-link#fixture", "https://claude.ai/other#fixture",
		"https://claude.ai/magic-link?next=elsewhere#fixture", "https://elsewhere.invalid/#fixture",
	} {
		if safeMailWebURL(raw) != "" {
			t.Fatal("unexpected fragment destination accepted")
		}
	}
}

func TestMailHTTPStateIsScopedAndDoesNotLeakServiceSecrets(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	if err := os.MkdirAll(filepath.Join(s.profile, mailMessageDirName, mailMessagesDirName, account), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/mail/test-cage-pilot.eml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.profile, mailMessageDirName, mailMessagesDirName, account, "test-cage-pilot.eml"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	service := newFakeMailWatch(testTime())
	tasks := newMailTaskStore(s.profile, service)
	tasks.now = func() time.Time { return testTime() }
	s.mailCtl = &mailController{
		configured: true,
		service:    service,
		tasks:      tasks,
		identities: map[string]string{account: "test-recipient@example.com"},
		messages:   newMailMessageStore(s.profile),
	}
	response := request(s, "GET", "/api/mail", "", "", true)
	if response.Code != http.StatusOK {
		t.Fatalf("state: %d %s", response.Code, response.Body.String())
	}
	var view mailStateView
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Configured || len(view.Accounts) != 1 || view.Accounts[0].Mailbox != "test-recipient@example.com" ||
		len(view.Accounts[0].Messages) != 1 || !view.Accounts[0].Messages[0].Test {
		t.Fatalf("state view: %+v", view)
	}
	body := response.Body.String()
	for _, secret := range []string{"LOCAL_MAIL_WATCH", "service-token", "https://mail.example.com", "Received"} {
		if strings.Contains(body, secret) {
			t.Fatalf("state leaked %q", secret)
		}
	}
}

func TestMailHTTPCreatesTaskAndOpensOnlyMessageLinks(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	dir := filepath.Join(s.profile, mailMessageDirName, mailMessagesDirName, account)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/mail/test-cage-pilot.eml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test-cage-pilot.eml"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	service := newFakeMailWatch(testTime())
	tasks := newMailTaskStore(s.profile, service)
	tasks.now = func() time.Time { return testTime() }
	controller := &mailController{
		configured: true,
		service:    service,
		tasks:      tasks,
		identities: map[string]string{account: "test-recipient@example.com"},
		messages:   newMailMessageStore(s.profile),
	}
	s.mailCtl = controller
	var openedAccount string
	var openedLink string
	s.mailLinkOpen = func(_ context.Context, a claudeAccount, link string) error {
		openedAccount, openedLink = a.ID, link
		return nil
	}
	response := request(s, "POST", "/api/mail/accounts/"+account+"/tasks", s.origin, `{}`, true)
	if response.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", response.Code, response.Body.String())
	}
	var task mailTaskState
	if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil || task.ID != "task-1" || task.Status != "pending" {
		t.Fatalf("task response: %+v %v", task, err)
	}
	response = request(s, "POST", "/api/mail/accounts/"+account+"/messages/test-cage-pilot/open-link", s.origin,
		`{"url":"https://example.com/cage-pilot/TEST-0001"}`, true)
	if response.Code != http.StatusOK || openedAccount != account || openedLink != "https://example.com/cage-pilot/TEST-0001" {
		t.Fatalf("open link: %d %s account=%q link=%q", response.Code, response.Body.String(), openedAccount, openedLink)
	}
	const sample = "https://claude.ai/magic-link#fixture"
	const mime = "From: operator@example.test\r\nContent-Type: text/html\r\n\r\n<a href=\"" + sample + "\">Sign in</a>"
	if err := os.WriteFile(filepath.Join(dir, "test-fragment.eml"), []byte(mime), 0600); err != nil {
		t.Fatal(err)
	}
	response = request(s, "POST", "/api/mail/accounts/"+account+"/messages/test-fragment/open-link", s.origin,
		`{"url":"`+sample+`"}`, true)
	if response.Code != http.StatusOK || openedAccount != account || openedLink != sample {
		t.Fatal("mail action did not deliver original fragment to account browser")
	}
	openedLink = ""
	response = request(s, "POST", "/api/mail/accounts/"+account+"/messages/test-cage-pilot/open-link", s.origin,
		`{"url":"https://example.com/not-in-message"}`, true)
	if response.Code != http.StatusBadRequest || openedLink != "" {
		t.Fatalf("foreign link opened: %d %s", response.Code, response.Body.String())
	}
	response = request(s, "POST", "/api/mail/accounts/"+strings.Repeat("b", 24)+"/messages/test-cage-pilot/open-link", s.origin,
		`{"url":"https://example.com/cage-pilot/TEST-0001"}`, true)
	if response.Code != http.StatusNotFound {
		t.Fatalf("cross-account link: %d", response.Code)
	}
	response = request(s, "GET", "/api/mail/accounts/"+strings.Repeat("b", 24)+"/messages/test-cage-pilot", "", "", true)
	if response.Code != http.StatusNotFound {
		t.Fatalf("cross-account detail: %d", response.Code)
	}
}

func TestMailHTTPTestEntryBindsKnownIDWithoutPOST(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	service := newFakeMailWatch(testTime())
	tasks := newMailTaskStore(s.profile, service)
	tasks.now = func() time.Time { return testTime() }
	s.mailCtl = &mailController{
		configured:   true,
		service:      service,
		tasks:        tasks,
		identities:   map[string]string{account: "test-recipient@example.com"},
		testAccounts: map[string]bool{account: true},
		messages:     newMailMessageStore(s.profile),
	}
	body := `{"account_id":"` + account + `","task_id":"mini-task-9"}`
	response := request(s, "POST", "/api/mail/test-tasks", s.origin, body, true)
	if response.Code != http.StatusNotFound {
		t.Fatalf("test entry exposed without gate: %d", response.Code)
	}
	s.mailCtl.testEntry = true
	response = request(s, "GET", "/api/mail", "", "", true)
	if response.Code != http.StatusOK {
		t.Fatalf("mail state: %d %s", response.Code, response.Body.String())
	}
	var view mailStateView
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil || len(view.Accounts) != 1 || !view.Accounts[0].TestAccount {
		t.Fatalf("test account boundary missing from state: %+v %v", view, err)
	}
	service.mu.Lock()
	service.task.Recipient = "other@example.com"
	service.mu.Unlock()
	response = request(s, "POST", "/api/mail/test-tasks", s.origin, body, true)
	if response.Code == http.StatusOK {
		t.Fatal("recipient mismatch was bound")
	}
	service.mu.Lock()
	service.task.Recipient = "test-recipient@example.com"
	service.mu.Unlock()
	response = request(s, "POST", "/api/mail/test-tasks", s.origin, body, true)
	if response.Code != http.StatusOK {
		t.Fatalf("test binding: %d %s", response.Code, response.Body.String())
	}
	var task mailTaskState
	if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil || !task.Test || task.ID != "mini-task-9" {
		t.Fatalf("test task not marked: %+v %v", task, err)
	}
	if creates, _, _ := fakeCounts(service); creates != 0 {
		t.Fatalf("test binding used POST /v1/tasks: %d creates", creates)
	}
	response = request(s, "POST", "/api/mail/accounts/"+account+"/tasks", s.origin, `{}`, true)
	if response.Code != http.StatusForbidden {
		t.Fatalf("test account entered the production task route: %d", response.Code)
	}
	if creates, _, _ := fakeCounts(service); creates != 0 {
		t.Fatalf("production route created a task for a test account: %d creates", creates)
	}
}

func TestMailHTTPRequiresAssignedMailbox(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	service := newFakeMailWatch(testTime())
	s.mailCtl = &mailController{
		configured: true,
		service:    service,
		tasks:      newMailTaskStore(s.profile, service),
		identities: map[string]string{},
		messages:   newMailMessageStore(s.profile),
	}
	response := request(s, "POST", "/api/mail/accounts/"+account+"/tasks", s.origin, `{}`, true)
	if response.Code != http.StatusForbidden {
		t.Fatalf("unassigned mailbox created a task: %d", response.Code)
	}
}

func testTime() time.Time {
	return time.Unix(1700000000, 0)
}

func writeMailAccount(t *testing.T, s *Server, id string, browser bool) {
	t.Helper()
	list := claudeAccountList{Accounts: []claudeAccount{{
		ID: id, Source: "managed", Label: "工作", Number: 1, Status: "ready",
		BrowserProfile: browser, DesktopInstanceID: id,
	}}}
	if err := writePrivate(filepath.Join(s.profile, "claude-accounts.json"), list); err != nil {
		t.Fatal(err)
	}
}

func TestMailHTTPTestEntryCreatesThroughMiniTestEndpoint(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	service := newFakeMailWatch(testTime())
	tasks := newMailTaskStore(s.profile, service)
	tasks.now = func() time.Time { return testTime() }
	s.mailCtl = &mailController{
		configured:   true,
		service:      service,
		tasks:        tasks,
		identities:   map[string]string{account: "test-recipient@example.com"},
		testAccounts: map[string]bool{account: true},
		testEntry:    true,
		messages:     newMailMessageStore(s.profile),
	}
	response := request(s, "POST", "/api/mail/test-tasks", s.origin, `{"account_id":"`+account+`"}`, true)
	if response.Code != http.StatusCreated {
		t.Fatalf("test task create: %d %s", response.Code, response.Body.String())
	}
	var task mailTaskState
	if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil || !task.Test || task.Status != "pending" {
		t.Fatalf("test task response: %+v %v", task, err)
	}
	if creates, _, _ := fakeCounts(service); creates != 0 {
		t.Fatalf("test entry used formal POST /v1/tasks: %d", creates)
	}
	if testCreates := fakeTestCount(service); testCreates != 1 {
		t.Fatalf("test endpoint create count: %d", testCreates)
	}
	service.mu.Lock()
	service.task.Status = "mail_received"
	service.task.Folder = "INBOX"
	service.mu.Unlock()
	tasks.pollOnce(t.Context())
	state, _ := tasks.state(account)
	if state.Status != "mail_received" || state.Folder != "INBOX" {
		t.Fatalf("created test task was not polled: %+v", state)
	}
}

func TestMailHTTPTestEntryReportsMissingMiniEndpoint(t *testing.T) {
	s := testServer(t)
	account := strings.Repeat("a", 24)
	writeMailAccount(t, s, account, true)
	service := newFakeMailWatch(testTime())
	service.testCreateErr = &mailWatchStatusError{status: http.StatusNotFound}
	tasks := newMailTaskStore(s.profile, service)
	tasks.now = func() time.Time { return testTime() }
	s.mailCtl = &mailController{
		configured:   true,
		service:      service,
		tasks:        tasks,
		identities:   map[string]string{account: "test-recipient@example.com"},
		testAccounts: map[string]bool{account: true},
		testEntry:    true,
		messages:     newMailMessageStore(s.profile),
	}
	response := request(s, "POST", "/api/mail/test-tasks", s.origin, `{"account_id":"`+account+`"}`, true)
	if response.Code != http.StatusNotImplemented || !strings.Contains(response.Body.String(), "mini 尚未部署测试创建接口") {
		t.Fatalf("missing endpoint response: %d %s", response.Code, response.Body.String())
	}
	if creates, _, _ := fakeCounts(service); creates != 0 {
		t.Fatalf("missing endpoint fell back to formal task: %d", creates)
	}
	if _, ok := tasks.state(account); ok {
		t.Fatal("missing endpoint persisted a task")
	}
}
