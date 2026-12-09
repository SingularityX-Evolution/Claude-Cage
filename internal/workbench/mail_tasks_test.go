package workbench

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeMailWatch struct {
	mu        sync.Mutex
	task      mailTaskView
	createErr error
	getErr    error
	creates   int
	gets      int
	recipient string
}

func (f *fakeMailWatch) Health(context.Context) error { return nil }

func (f *fakeMailWatch) CreateTask(_ context.Context, recipient string) (mailTaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	f.recipient = recipient
	if f.createErr != nil {
		return mailTaskView{}, f.createErr
	}
	task := f.task
	task.Recipient = recipient
	return task, nil
}

func (f *fakeMailWatch) GetTask(_ context.Context, id string) (mailTaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if f.getErr != nil {
		return mailTaskView{}, f.getErr
	}
	task := f.task
	task.ID = id
	return task, nil
}

func newFakeMailWatch(started time.Time) *fakeMailWatch {
	start := started.UnixMilli()
	return &fakeMailWatch{task: mailTaskView{
		ID: "task-1", Recipient: "test-recipient@example.com",
		Started: start, Expires: start + mailWatchTaskWindow.Milliseconds(), Status: "pending",
	}}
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
	service.mu.Lock()
	creates := service.creates
	service.mu.Unlock()
	if creates != 1 {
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
	service.mu.Lock()
	gets := service.gets
	service.mu.Unlock()
	store.pollOnce(t.Context())
	service.mu.Lock()
	after := service.gets
	service.mu.Unlock()
	if after != gets {
		t.Fatal("terminal task kept polling")
	}
}

func TestMailTaskStoreTimeoutUsesRequiredNotice(t *testing.T) {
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
	if !ok || state.Status != "expired" || state.TimeoutMessage != "五分钟内未检测到验证邮件" || state.RemainingMS != 0 {
		t.Fatalf("expired state: %+v", state)
	}
	store.pollOnce(t.Context())
	state, _ = store.state(account)
	if state.Status != "expired" || state.TimeoutMessage != "五分钟内未检测到验证邮件" {
		t.Fatalf("poll did not persist expiry: %+v", state)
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
	if err := writeFileForTest(path, `{"version":1,"accounts":{"`+strings.Repeat("a", 24)+`":"test-recipient@example.com"}}`); err != nil {
		t.Fatal(err)
	}
	identities, err := loadMailIdentities(profile)
	if err != nil || identities[strings.Repeat("a", 24)] != "test-recipient@example.com" {
		t.Fatalf("valid identity file: %v %v", identities, err)
	}
	if err := writeFileForTest(path, `{"version":1,"accounts":{"bad":"test-recipient@example.com"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := loadMailIdentities(profile); err == nil {
		t.Fatal("invalid account ID accepted")
	}
	if validMailbox("Name <test-recipient@example.com>") || validMailbox("test-recipient@example") || validMailbox("") {
		t.Fatal("invalid mailbox accepted")
	}
}

func writeFileForTest(path, data string) error {
	return os.WriteFile(path, []byte(data), 0o600)
}
