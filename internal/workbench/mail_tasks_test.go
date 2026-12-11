package workbench

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeMailWatch struct {
	mu            sync.Mutex
	task          mailTaskView
	returnedID    string
	createErr     error
	testCreateErr error
	getErr        error
	creates       int
	testCreates   int
	gets          int
	lastGetID     string

	original       mailOriginal
	originalErr    error
	originals      int
	lastOriginalID string
	lastRecipient  string
}

func (f *fakeMailWatch) Health(context.Context) error { return nil }

func (f *fakeMailWatch) CreateTask(_ context.Context, recipient string) (mailTaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	f.lastRecipient = recipient
	if f.createErr != nil {
		return mailTaskView{}, f.createErr
	}
	task := f.task
	task.Recipient = recipient
	return task, nil
}

func (f *fakeMailWatch) CreateTestTask(_ context.Context, recipient string) (mailTaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.testCreates++
	f.lastRecipient = recipient
	if f.testCreateErr != nil {
		return mailTaskView{}, f.testCreateErr
	}
	task := f.task
	task.Recipient = recipient
	return task, nil
}

func (f *fakeMailWatch) GetTask(_ context.Context, id string) (mailTaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	f.lastGetID = id
	if f.getErr != nil {
		return mailTaskView{}, f.getErr
	}
	task := f.task
	if f.returnedID != "" {
		task.ID = f.returnedID
	} else {
		task.ID = id
	}
	return task, nil
}

func (f *fakeMailWatch) Original(_ context.Context, id string) (mailOriginal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.originals++
	f.lastOriginalID = id
	if f.originalErr != nil {
		return mailOriginal{}, f.originalErr
	}
	return f.original, nil
}

func newFakeMailWatch(started time.Time) *fakeMailWatch {
	start := started.UnixMilli()
	return &fakeMailWatch{
		task: mailTaskView{
			ID: "task-1", Recipient: "test-recipient@example.com",
			Started: start, Expires: start + mailWatchTaskWindow.Milliseconds(), Status: "pending",
		},
		originalErr: errMailOriginalForbidden,
	}
}

func fakeCounts(service *fakeMailWatch) (creates, gets int, lastID string) {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.creates, service.gets, service.lastGetID
}

func fakeTestCount(service *fakeMailWatch) int {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.testCreates
}

func TestMailTaskStorePersistsIDAcrossReload(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return started }
	task, err := store.create(t.Context(), strings.Repeat("a", 24), "test-recipient@example.com", false)
	if err != nil || task.ID != "task-1" || task.Status != "pending" {
		t.Fatalf("create: %+v %v", task, err)
	}
	reloaded := newMailTaskStore(profile, service)
	reloaded.now = func() time.Time { return started }
	state, ok := reloaded.state(strings.Repeat("a", 24))
	if !ok || state.ID != "task-1" || state.Status != "pending" || state.RemainingMS != mailWatchTaskWindow.Milliseconds() {
		t.Fatalf("reload lost the original task: %+v", state)
	}
}

func TestMailTaskStoreReusesPendingAndIsolatesAccounts(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return started }
	a, b := strings.Repeat("a", 24), strings.Repeat("b", 24)
	if _, err := store.create(t.Context(), a, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.create(t.Context(), a, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	if creates, _, _ := fakeCounts(service); creates != 1 {
		t.Fatalf("pending task was not reused: %d creates", creates)
	}
	if _, err := store.create(t.Context(), a, "other-recipient@example.com", false); err == nil {
		t.Fatal("a second recipient replaced the pending task")
	}
	if _, ok := store.state(b); ok {
		t.Fatal("account b saw account a's task")
	}
	if _, err := store.create(t.Context(), b, "other-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	if state, ok := store.state(b); !ok || state.Recipient != "other-recipient@example.com" {
		t.Fatal("account b task was not independent")
	}
}

func TestMailTaskStorePollTransitionsAndKeepsIDOnTransientErrors(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	now := started
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return now }
	account := strings.Repeat("a", 24)
	if _, err := store.create(t.Context(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	service.getErr = errMailWatchUnauthorized
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ := store.state(account)
	if state.ID != "task-1" || state.Status != "pending" || state.ErrorKind != "unauthorized" {
		t.Fatalf("401 did not stay on the same pending task: %+v", state)
	}
	service.mu.Lock()
	service.getErr = errMailWatchUnavailable
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.ID != "task-1" || state.ErrorKind != "unavailable" {
		t.Fatalf("503 did not stay on the same pending task: %+v", state)
	}
	service.mu.Lock()
	service.getErr = nil
	service.task.Status = "mail_received"
	service.task.Folder = "SPAM"
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.Status != "mail_received" || state.Folder != "SPAM" || state.ErrorKind != "" {
		t.Fatalf("received folder lost: %+v", state)
	}
	_, gets, _ := fakeCounts(service)
	store.pollOnce(t.Context())
	if _, after, _ := fakeCounts(service); after != gets {
		t.Fatal("terminal task kept polling")
	}
}

func TestMailTaskStoreCountdownEndsWithoutLocalTerminalState(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	now := started
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return now }
	account := strings.Repeat("a", 24)
	if _, err := store.create(t.Context(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	now = started.Add(301 * time.Second)
	state, ok := store.state(account)
	if !ok || state.Status != "pending" || !state.CountdownEnded || state.RemainingMS != 0 || state.TimeoutMessage != "" {
		t.Fatalf("local clock must not invent an expired terminal state: %+v", state)
	}
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.Status != "pending" || !state.CountdownEnded || state.TimeoutMessage != "" {
		t.Fatalf("a pending GET after the deadline is still pending: %+v", state)
	}
	service.mu.Lock()
	service.task.Status = "expired"
	service.task.Folder = ""
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.Status != "expired" || state.TimeoutMessage != "五分钟内未检测到验证邮件" || state.CountdownEnded {
		t.Fatalf("the server terminal state was not adopted: %+v", state)
	}
	_, gets, _ := fakeCounts(service)
	store.pollOnce(t.Context())
	if _, after, _ := fakeCounts(service); after != gets {
		t.Fatal("server terminal state kept polling")
	}
}

func TestMailTaskStoreTransportErrorsAreNotSyncFailed(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	now := started
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return now }
	account := strings.Repeat("a", 24)
	if _, err := store.create(t.Context(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	now = started.Add(301 * time.Second)
	service.mu.Lock()
	service.getErr = errMailWatchUnavailable
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ := store.state(account)
	if state.Status != "pending" || state.ErrorKind != "unavailable" || !state.CountdownEnded {
		t.Fatalf("transport error invented a terminal state: %+v", state)
	}
	_, gets, _ := fakeCounts(service)
	store.pollOnce(t.Context())
	_, after, lastID := fakeCounts(service)
	if after != gets+1 || lastID != "task-1" {
		t.Fatalf("retry did not query the original ID: gets=%d after=%d id=%q", gets, after, lastID)
	}
	service.mu.Lock()
	service.getErr = errors.New("unexpected GET rejection")
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.Status != "pending" || state.ErrorKind != "rejected" {
		t.Fatalf("rejected GET was reported as sync_failed: %+v", state)
	}
	service.mu.Lock()
	service.getErr = nil
	service.task.Status = "sync_failed"
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.Status != "sync_failed" || state.ErrorKind != "sync_failed" {
		t.Fatalf("real service sync_failed was not adopted: %+v", state)
	}
	_, gets, _ = fakeCounts(service)
	store.pollOnce(t.Context())
	if _, after, _ := fakeCounts(service); after != gets {
		t.Fatal("real sync_failed terminal state kept polling")
	}
}

func TestMailTestTaskBindingUsesGETAndKeepsProductionBoundary(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return started }
	account := strings.Repeat("a", 24)
	task, err := store.bindExisting(t.Context(), account, "mini-task-9", "test-recipient@example.com")
	if err != nil || task.ID != "mini-task-9" || !task.Test || task.Status != "pending" {
		t.Fatalf("bind: %+v %v", task, err)
	}
	if creates, gets, lastID := fakeCounts(service); creates != 0 || gets != 1 || lastID != "mini-task-9" {
		t.Fatalf("binding did not use only GET: creates=%d gets=%d id=%q", creates, gets, lastID)
	}
	service.mu.Lock()
	service.task.Status = "mail_received"
	service.task.Folder = "INBOX"
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ := store.state(account)
	if state.Status != "mail_received" || state.Folder != "INBOX" {
		t.Fatalf("bound task was not polled through GET: %+v", state)
	}
	if _, gets, lastID := fakeCounts(service); gets != 2 || lastID != "mini-task-9" {
		t.Fatalf("poll did not query the bound ID: gets=%d id=%q", gets, lastID)
	}
}

func TestMailTestTaskBindingRejectsMismatches(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	account := strings.Repeat("a", 24)
	for name, prepare := range map[string]func(*fakeMailWatch){
		"returned ID": func(service *fakeMailWatch) { service.returnedID = "other-task" },
		"recipient":   func(service *fakeMailWatch) { service.task.Recipient = "other@example.com" },
	} {
		service := newFakeMailWatch(started)
		prepare(service)
		store := newMailTaskStore(t.TempDir(), service)
		store.now = func() time.Time { return started }
		if _, err := store.bindExisting(t.Context(), account, "mini-task-9", "test-recipient@example.com"); err == nil {
			t.Fatalf("%s mismatch accepted", name)
		}
		if _, ok := store.state(account); ok {
			t.Fatalf("%s mismatch persisted a task", name)
		}
		if creates, _, _ := fakeCounts(service); creates != 0 {
			t.Fatalf("%s mismatch created a task", name)
		}
	}
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return started }
	if _, err := store.create(t.Context(), account, "test-recipient@example.com", false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.bindExisting(t.Context(), account, "task-1", "test-recipient@example.com"); err == nil {
		t.Fatal("bound a production task as a test task")
	}
	if _, err := store.bindExisting(t.Context(), account, "task-2", "test-recipient@example.com"); err == nil {
		t.Fatal("replaced an active production task with a test binding")
	}
}

func TestMailTaskStoreRejectsCorruptPersistenceWithoutLosingIt(t *testing.T) {
	profile := t.TempDir()
	if err := writeFileForTest(filepath.Join(profile, mailTaskFileName), `{"version":1,"tasks":[{"id":"task-1"}]}`); err != nil {
		t.Fatal(err)
	}
	service := newFakeMailWatch(time.Now())
	store := newMailTaskStore(profile, service)
	if _, err := store.create(t.Context(), strings.Repeat("a", 24), "test-recipient@example.com", false); err == nil {
		t.Fatal("corrupt task file was overwritten")
	}
}

func TestMailIdentityFileValidatesAssignments(t *testing.T) {
	profile := t.TempDir()
	path := filepath.Join(profile, mailIdentityFileName)
	account := strings.Repeat("a", 24)
	if err := writeFileForTest(path, `{"version":1,"accounts":{"`+account+`":"test-recipient@example.com"},"test_accounts":["`+account+`"]}`); err != nil {
		t.Fatal(err)
	}
	identities, testAccounts, err := loadMailIdentities(profile)
	if err != nil || identities[account] != "test-recipient@example.com" || !testAccounts[account] {
		t.Fatalf("valid identity file: %v %v %v", identities, testAccounts, err)
	}
	if err := writeFileForTest(path, `{"version":1,"accounts":{"bad":"test-recipient@example.com"}}`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadMailIdentities(profile); err == nil {
		t.Fatal("invalid account ID accepted")
	}
	if err := writeFileForTest(path, `{"version":1,"accounts":{},"test_accounts":["`+account+`"]}`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadMailIdentities(profile); err == nil {
		t.Fatal("test account without an assigned mailbox accepted")
	}
	if err := writeFileForTest(path, `{"version":1,"accounts":{"`+account+`":"test-recipient@example.com"},"test_accounts":["`+account+`","`+account+`"]}`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadMailIdentities(profile); err == nil {
		t.Fatal("duplicate test account accepted")
	}
	if err := writeFileForTest(path, `{"version":1,"accounts":{"`+account+`":"test-recipient@example.com","`+strings.Repeat("b", 24)+`":"TEST-RECIPIENT@example.com"}}`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadMailIdentities(profile); err == nil {
		t.Fatal("duplicate mailbox assignment accepted")
	}
	if validMailbox("Name <test-recipient@example.com>") || validMailbox("test-recipient@example") || validMailbox("") {
		t.Fatal("invalid mailbox accepted")
	}
}

func writeFileForTest(path, data string) error {
	return os.WriteFile(path, []byte(data), 0o600)
}

func TestMailTestTaskCreateUsesTestEndpoint(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	service := newFakeMailWatch(started)
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return started }
	account := strings.Repeat("a", 24)
	task, err := store.create(t.Context(), account, "test-recipient@example.com", true)
	if err != nil || !task.Test || task.Status != "pending" {
		t.Fatalf("test create: %+v %v", task, err)
	}
	if creates, _, _ := fakeCounts(service); creates != 0 {
		t.Fatalf("test create used the formal task route: %d", creates)
	}
	if testCreates := fakeTestCount(service); testCreates != 1 {
		t.Fatalf("test create count: %d", testCreates)
	}
	state, ok := store.state(account)
	if !ok || state.ID != "task-1" || !state.Test {
		t.Fatalf("test task not persisted: %+v", state)
	}
	service.mu.Lock()
	service.task.Status = "mail_received"
	service.task.Folder = "SPAM"
	service.mu.Unlock()
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.Status != "mail_received" || state.Folder != "SPAM" {
		t.Fatalf("test task was not polled: %+v", state)
	}
}

func TestMailTestTaskCreateMissingEndpointIsExplicit(t *testing.T) {
	profile := t.TempDir()
	started := time.Unix(1700000000, 0)
	service := newFakeMailWatch(started)
	service.testCreateErr = &mailWatchStatusError{status: 404}
	store := newMailTaskStore(profile, service)
	store.now = func() time.Time { return started }
	account := strings.Repeat("a", 24)
	_, err := store.create(t.Context(), account, "test-recipient@example.com", true)
	if err == nil || mailWatchStatus(err) != 404 {
		t.Fatalf("missing test endpoint error: %v", err)
	}
	if creates, _, _ := fakeCounts(service); creates != 0 {
		t.Fatalf("missing test endpoint fell back to formal create: %d", creates)
	}
	if _, ok := store.state(account); ok {
		t.Fatal("missing test endpoint persisted a task")
	}
}
