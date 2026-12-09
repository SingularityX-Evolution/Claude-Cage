package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/mail"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	mailTaskFileName     = "mail-tasks.json"
	mailIdentityFileName = "mail-identities.json"
	mailTaskFileVersion  = 1
)

// mailTask is persisted so a controller restart, a tunnel change or a browser
// reconnect keeps polling the same Local Mail Watch task ID.
type mailTask struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	Recipient string `json:"recipient"`
	Started   int64  `json:"started"`
	Expires   int64  `json:"expires"`
	Status    string `json:"status"`
	Folder    string `json:"folder,omitempty"`
	Test      bool   `json:"test,omitempty"`
	Failure   string `json:"failure,omitempty"`
	CheckedAt int64  `json:"checked_at,omitempty"`
}

type mailTaskFile struct {
	Version int        `json:"version"`
	Tasks   []mailTask `json:"tasks"`
}

// mailTaskState is the user-facing task. It never contains the service URL or
// token; only a stable error kind and a short operator-facing sentence.
type mailTaskState struct {
	ID             string `json:"id"`
	Recipient      string `json:"recipient"`
	Started        int64  `json:"started"`
	Expires        int64  `json:"expires"`
	Status         string `json:"status"`
	Folder         string `json:"folder,omitempty"`
	Test           bool   `json:"test,omitempty"`
	RemainingMS    int64  `json:"remaining_ms"`
	ErrorKind      string `json:"error_kind,omitempty"`
	Error          string `json:"error,omitempty"`
	TimeoutMessage string `json:"timeout_message,omitempty"`
}

type mailTaskStore struct {
	mu      sync.Mutex
	pollMu  sync.Mutex
	path    string
	service mailWatchService
	now     func() time.Time
	tasks   map[string]mailTask
	loadErr error
}

func newMailTaskStore(profile string, service mailWatchService) *mailTaskStore {
	store := &mailTaskStore{
		path:    filepath.Join(profile, mailTaskFileName),
		service: service,
		now:     time.Now,
		tasks:   map[string]mailTask{},
	}
	store.load()
	return store
}

func (m *mailTaskStore) load() {
	data, err := os.ReadFile(m.path)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		m.loadErr = errors.New("邮件任务记录无法读取，请检查配置目录或恢复备份")
		return
	}
	var file mailTaskFile
	if json.Unmarshal(data, &file) != nil || file.Version != mailTaskFileVersion {
		m.loadErr = errors.New("邮件任务记录已损坏，请恢复备份")
		return
	}
	seen := map[string]bool{}
	for _, task := range file.Tasks {
		if !validMailTaskID(task.ID) || !validClaudeID(task.AccountID) || !validMailbox(task.Recipient) ||
			task.Started <= 0 || task.Expires <= task.Started || !validMailStatus(task.Status, task.Folder) ||
			seen[task.AccountID] {
			m.loadErr = errors.New("邮件任务记录已损坏，请恢复备份")
			return
		}
		seen[task.AccountID] = true
		m.tasks[task.AccountID] = task
	}
}

func (m *mailTaskStore) saveLocked() error {
	tasks := make([]mailTask, 0, len(m.tasks))
	for _, task := range m.tasks {
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].AccountID < tasks[j].AccountID })
	return writePrivate(m.path, mailTaskFile{Version: mailTaskFileVersion, Tasks: tasks})
}

func (m *mailTaskStore) create(ctx context.Context, accountID, recipient string, test bool) (mailTask, error) {
	if !validClaudeID(accountID) {
		return mailTask{}, errors.New("账号标识无效")
	}
	if !validMailbox(recipient) {
		return mailTask{}, errors.New("收件邮箱无效")
	}
	m.mu.Lock()
	if m.loadErr != nil {
		err := m.loadErr
		m.mu.Unlock()
		return mailTask{}, err
	}
	now := m.now()
	if existing, ok := m.tasks[accountID]; ok && existing.Status == "pending" && now.UnixMilli() < existing.Expires {
		if !sameMailbox(existing.Recipient, recipient) {
			m.mu.Unlock()
			return mailTask{}, errors.New("该账号已有进行中的邮件任务，请等待其结束")
		}
		m.mu.Unlock()
		return existing, nil
	}
	m.mu.Unlock()

	if m.service == nil {
		return mailTask{}, errors.New("邮件服务尚未配置")
	}
	view, err := m.service.CreateTask(ctx, recipient)
	if err != nil {
		return mailTask{}, err
	}
	task := mailTask{
		ID:        view.ID,
		AccountID: accountID,
		Recipient: view.Recipient,
		Started:   view.Started,
		Expires:   view.Expires,
		Status:    view.Status,
		Folder:    view.Folder,
		Test:      test,
		CheckedAt: m.now().UnixMilli(),
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return mailTask{}, m.loadErr
	}
	m.tasks[accountID] = task
	if err := m.saveLocked(); err != nil {
		delete(m.tasks, accountID)
		return mailTask{}, errors.New("无法保存邮件任务，请检查配置目录")
	}
	return task, nil
}

// pollOnce refreshes every task that can still change. A transport or
// authentication failure keeps the original ID and status and only records a
// visible error, so a reconnect resumes the same watch.
func (m *mailTaskStore) pollOnce(ctx context.Context) {
	m.pollMu.Lock()
	defer m.pollMu.Unlock()
	if m.service == nil {
		return
	}
	m.mu.Lock()
	if m.loadErr != nil {
		m.mu.Unlock()
		return
	}
	pending := make([]mailTask, 0, len(m.tasks))
	for _, task := range m.tasks {
		if task.Status == "pending" || task.Status == "sync_failed" {
			pending = append(pending, task)
		}
	}
	m.mu.Unlock()
	for _, task := range pending {
		if ctx.Err() != nil {
			return
		}
		view, err := m.service.GetTask(ctx, task.ID)
		m.mu.Lock()
		current, ok := m.tasks[task.AccountID]
		if !ok || current.ID != task.ID {
			m.mu.Unlock()
			continue
		}
		now := m.now().UnixMilli()
		changed := false
		if err != nil {
			switch {
			case errors.Is(err, errMailWatchUnauthorized):
				current.Failure = "unauthorized"
				changed = true
			case errors.Is(err, errMailWatchUnavailable):
				current.Failure = "unavailable"
				changed = true
			default:
				current.Status = "sync_failed"
				current.Folder = ""
				current.Failure = "sync_failed"
				changed = true
			}
		} else {
			current.Status = view.Status
			current.Folder = view.Folder
			current.Failure = ""
			current.CheckedAt = now
			changed = true
		}
		if current.Status == "pending" && now >= current.Expires {
			current.Status = "expired"
			current.Folder = ""
		}
		if changed {
			m.tasks[task.AccountID] = current
			_ = m.saveLocked()
		}
		m.mu.Unlock()
	}
}

func (m *mailTaskStore) run(ctx context.Context) {
	if m.service == nil {
		return
	}
	ticker := time.NewTicker(mailWatchPollInterval)
	defer ticker.Stop()
	m.pollOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.pollOnce(ctx)
		}
	}
}

func (m *mailTaskStore) state(accountID string) (mailTaskState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[accountID]
	if !ok {
		return mailTaskState{}, false
	}
	now := m.now().UnixMilli()
	status := task.Status
	if status == "pending" && now >= task.Expires {
		status = "expired"
	}
	state := mailTaskState{
		ID:          task.ID,
		Recipient:   task.Recipient,
		Started:     task.Started,
		Expires:     task.Expires,
		Status:      status,
		Folder:      task.Folder,
		Test:        task.Test,
		RemainingMS: max(0, task.Expires-now),
	}
	if status == "mail_received" && state.Folder == "" {
		state.Folder = task.Folder
	}
	if status == "expired" {
		state.TimeoutMessage = mailWatchTimeoutNotice
	}
	switch task.Failure {
	case "unauthorized":
		state.ErrorKind = "unauthorized"
		state.Error = "邮件服务鉴权失败，请联系管理员检查服务凭据"
	case "unavailable":
		state.ErrorKind = "unavailable"
		state.Error = "邮件服务暂时不可用，将自动重试"
	case "sync_failed":
		state.ErrorKind = "sync_failed"
		state.Error = "邮件任务同步失败，请重新建立任务"
	}
	if status == "sync_failed" && state.Error == "" {
		state.ErrorKind = "sync_failed"
		state.Error = "邮件任务同步失败，请重新建立任务"
	}
	return state, true
}

func (m *mailTaskStore) clear(accountID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tasks, accountID)
	_ = m.saveLocked()
}

// mail identities map an already signed-in Cage account to the mailbox that
// the trusted server assigned to it. The file is administrator-owned; no HTTP
// route writes it and the browser never receives its path.
type mailIdentityFile struct {
	Version  int               `json:"version"`
	Accounts map[string]string `json:"accounts"`
}

func loadMailIdentities(profile string) (map[string]string, error) {
	identities := map[string]string{}
	data, err := os.ReadFile(filepath.Join(profile, mailIdentityFileName))
	if os.IsNotExist(err) {
		return identities, nil
	}
	if err != nil {
		return identities, errors.New("邮件身份映射无法读取，请联系管理员")
	}
	var file mailIdentityFile
	if json.Unmarshal(data, &file) != nil || file.Version != 1 {
		return identities, errors.New("邮件身份映射已损坏，请联系管理员")
	}
	for id, mailbox := range file.Accounts {
		if !validClaudeID(id) || !validMailbox(mailbox) {
			return map[string]string{}, errors.New("邮件身份映射含无效记录，请联系管理员")
		}
		identities[id] = mailbox
	}
	return identities, nil
}

func validMailbox(raw string) bool {
	if raw == "" || len(raw) > 254 || strings.TrimSpace(raw) != raw {
		return false
	}
	if strings.ContainsAny(raw, "\r\n\t <>\"") {
		return false
	}
	address, err := mail.ParseAddress(raw)
	if err != nil || address.Name != "" || address.Address != raw {
		return false
	}
	at := strings.LastIndex(raw, "@")
	return at > 0 && at < len(raw)-1 && strings.Contains(raw[at+1:], ".")
}
