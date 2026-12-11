package workbench

import (
	"bytes"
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

	// Original body sync state. It is independent of the arrival status so a
	// service outage, an OAuth scope problem, or a restart never loses the
	// mail_received result and never triggers an unbounded request loop.
	Sync         string `json:"sync,omitempty"`
	SyncKind     string `json:"sync_kind,omitempty"`
	SyncFailure  string `json:"sync_failure,omitempty"`
	SyncAttempts int    `json:"sync_attempts,omitempty"`
	SyncNextAt   int64  `json:"sync_next_at,omitempty"`
	OriginalID   string `json:"original_id,omitempty"`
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
	CountdownEnded bool   `json:"countdown_ended,omitempty"`
	ErrorKind      string `json:"error_kind,omitempty"`
	Error          string `json:"error,omitempty"`
	TimeoutMessage string `json:"timeout_message,omitempty"`

	OriginalSynced    bool   `json:"original_synced,omitempty"`
	OriginalID        string `json:"original_id,omitempty"`
	OriginalErrorKind string `json:"original_error_kind,omitempty"`
	OriginalError     string `json:"original_error,omitempty"`
	OriginalRetryable bool   `json:"original_retryable,omitempty"`
}

type mailTaskStore struct {
	mu       sync.Mutex
	pollMu   sync.Mutex
	path     string
	service  mailWatchService
	messages *mailMessageStore
	now      func() time.Time
	tasks    map[string]mailTask
	loadErr  error
}

func newMailTaskStore(profile string, service mailWatchService) *mailTaskStore {
	store := &mailTaskStore{
		path:     filepath.Join(profile, mailTaskFileName),
		service:  service,
		messages: newMailMessageStore(profile),
		now:      time.Now,
		tasks:    map[string]mailTask{},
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
			!validMailSyncState(task.Sync) || task.Sync == "synced" && !validMailMessageID(task.OriginalID) ||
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
	if existing, ok := m.tasks[accountID]; ok && existing.Status == "pending" {
		if existing.Test != test || !sameMailbox(existing.Recipient, recipient) {
			m.mu.Unlock()
			return mailTask{}, errors.New("该账号已有另一类进行中的邮件任务，请等待其结束")
		}
		m.mu.Unlock()
		return existing, nil
	}
	m.mu.Unlock()

	if m.service == nil {
		return mailTask{}, errors.New("邮件服务尚未配置")
	}
	var view mailTaskView
	var err error
	if test {
		view, err = m.service.CreateTestTask(ctx, recipient)
	} else {
		view, err = m.service.CreateTask(ctx, recipient)
	}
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
		if task.Status == "pending" {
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
				// A rejected GET is not the service's terminal sync_failed
				// result. Keep the existing task and retry the same ID.
				current.Failure = "rejected"
				changed = true
			}
		} else {
			current.Status = view.Status
			current.Folder = view.Folder
			current.Failure = ""
			current.CheckedAt = now
			changed = true
		}
		if changed {
			m.tasks[task.AccountID] = current
			_ = m.saveLocked()
		}
		m.mu.Unlock()
	}
	m.syncLocked(ctx)
}

// bindExisting attaches an ID already created by the Mini-side local
// start-test. It never creates a task. The service response must carry the
// requested ID and the server-assigned mailbox for this account before any
// local state is written.
func (m *mailTaskStore) bindExisting(ctx context.Context, accountID, taskID, recipient string) (mailTask, error) {
	if !validClaudeID(accountID) {
		return mailTask{}, errors.New("账号标识无效")
	}
	if !validMailTaskID(taskID) {
		return mailTask{}, errors.New("测试任务编号无效")
	}
	if !validMailbox(recipient) {
		return mailTask{}, errors.New("收件邮箱无效")
	}
	if m.service == nil {
		return mailTask{}, errors.New("邮件服务尚未配置")
	}
	view, err := m.service.GetTask(ctx, taskID)
	if err != nil {
		return mailTask{}, err
	}
	if view.ID != taskID {
		return mailTask{}, errors.New("邮件服务返回的任务编号与绑定请求不一致")
	}
	if !sameMailbox(view.Recipient, recipient) {
		return mailTask{}, errors.New("任务收件人与该账号的服务端分配收件人不一致")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return mailTask{}, m.loadErr
	}
	previous, hadPrevious := m.tasks[accountID]
	if hadPrevious {
		if previous.ID == taskID && !previous.Test {
			return mailTask{}, errors.New("该任务不属于测试账号，拒绝绑定")
		}
		if previous.ID != taskID && !isTerminalMailStatus(previous.Status) {
			return mailTask{}, errors.New("该账号已有进行中的邮件任务，请等待其结束")
		}
	}
	task := mailTask{
		ID:        view.ID,
		AccountID: accountID,
		Recipient: view.Recipient,
		Started:   view.Started,
		Expires:   view.Expires,
		Status:    view.Status,
		Folder:    view.Folder,
		Test:      true,
		CheckedAt: m.now().UnixMilli(),
	}
	m.tasks[accountID] = task
	if err := m.saveLocked(); err != nil {
		if hadPrevious {
			m.tasks[accountID] = previous
		} else {
			delete(m.tasks, accountID)
		}
		return mailTask{}, errors.New("无法保存邮件任务，请检查配置目录")
	}
	return task, nil
}

func isTerminalMailStatus(status string) bool {
	return status == "mail_received" || status == "expired" || status == "sync_failed"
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
	countdownEnded := status == "pending" && now >= task.Expires
	state := mailTaskState{
		ID:             task.ID,
		Recipient:      task.Recipient,
		Started:        task.Started,
		Expires:        task.Expires,
		Status:         status,
		Folder:         task.Folder,
		Test:           task.Test,
		RemainingMS:    max(0, task.Expires-now),
		CountdownEnded: countdownEnded,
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
	case "rejected":
		state.ErrorKind = "rejected"
		state.Error = "邮件服务拒绝了查询请求，将保留原编号重试"
	case "sync_failed":
		state.ErrorKind = "sync_failed"
		state.Error = "邮件任务同步失败，请重新建立任务"
	}
	if status == "sync_failed" && state.Error == "" {
		state.ErrorKind = "sync_failed"
		state.Error = "邮件任务同步失败，请重新建立任务"
	}
	if status == "mail_received" {
		state.OriginalSynced = task.Sync == "synced"
		state.OriginalID = task.OriginalID
		if task.SyncFailure != "" {
			state.OriginalErrorKind = task.SyncKind
			state.OriginalError = task.SyncFailure
		}
		state.OriginalRetryable = task.Sync == "failed"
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
//
// Version 1 only maps managed account IDs to mailboxes. Version 2 adds the
// employee list that scopes an authenticated SSO employee to the managed
// accounts and assigned mailboxes they may use, while remaining readable for
// existing version 1 deployments.
type mailIdentityFile struct {
	Version      int                   `json:"version"`
	Accounts     map[string]string     `json:"accounts"`
	TestAccounts []string              `json:"test_accounts,omitempty"`
	Employees    []ssoEmployeeIdentity `json:"employees,omitempty"`
}

type mailIdentityConfig struct {
	Accounts     map[string]string
	TestAccounts map[string]bool
	Employees    []ssoEmployeeIdentity
}

// loadMailIdentities reads the administrator-owned mailbox map. A test account
// is a separate server-side designation; the test entry can bind only to one
// of those accounts and the ordinary task route refuses them.
func loadMailIdentities(profile string) (map[string]string, map[string]bool, error) {
	config, err := loadMailIdentityConfig(profile)
	return config.Accounts, config.TestAccounts, err
}

// encoding/json normally accepts repeated object members and keeps the last
// value. An assignment file must have just one interpretation by both readers.
func uniqueMappingKeys(d *json.Decoder) bool {
	token, err := d.Token()
	if err != nil {
		return false
	}
	opener, ok := token.(json.Delim)
	if !ok {
		return true
	}
	seen := map[string]bool{}
	for d.More() {
		if opener == '{' {
			key, err := d.Token()
			name, ok := key.(string)
			name = strings.ToLower(name)
			if err != nil || !ok || seen[name] {
				return false
			}
			seen[name] = true
		}
		if !uniqueMappingKeys(d) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

func loadMailIdentityConfig(profile string) (mailIdentityConfig, error) {
	config := mailIdentityConfig{Accounts: map[string]string{}, TestAccounts: map[string]bool{}}
	data, err := os.ReadFile(filepath.Join(profile, mailIdentityFileName))
	if os.IsNotExist(err) {
		return config, nil
	}
	if err != nil {
		return config, errors.New("邮件身份映射无法读取，请联系管理员")
	}
	var file mailIdentityFile
	if json.Unmarshal(data, &file) != nil || (file.Version != 1 && file.Version != 2) {
		return config, errors.New("邮件身份映射已损坏，请联系管理员")
	}
	if file.Version == 2 && !uniqueMappingKeys(json.NewDecoder(bytes.NewReader(data))) {
		return mailIdentityConfig{}, errors.New("员工身份映射含重复字段，请联系管理员")
	}
	seenMailbox := map[string]bool{}
	for id, mailbox := range file.Accounts {
		if !validClaudeID(id) || !validMailbox(mailbox) || seenMailbox[strings.ToLower(mailbox)] {
			return mailIdentityConfig{Accounts: map[string]string{}, TestAccounts: map[string]bool{}}, errors.New("邮件身份映射含无效或重复记录，请联系管理员")
		}
		seenMailbox[strings.ToLower(mailbox)] = true
		config.Accounts[id] = mailbox
	}
	for _, id := range file.TestAccounts {
		if !validClaudeID(id) || config.Accounts[id] == "" || config.TestAccounts[id] {
			return mailIdentityConfig{Accounts: map[string]string{}, TestAccounts: map[string]bool{}}, errors.New("邮件身份映射的测试账号无效，请联系管理员")
		}
		config.TestAccounts[id] = true
	}
	if file.Version != 2 && len(file.Employees) > 0 {
		return mailIdentityConfig{}, errors.New("员工身份映射需要版本 2")
	}
	if err := validateSSOEmployees(file.Employees, config.Accounts, seenMailbox); err != nil {
		return mailIdentityConfig{Accounts: map[string]string{}, TestAccounts: map[string]bool{}}, err
	}
	for _, employee := range file.Employees {
		for _, account := range employee.Accounts {
			config.Accounts[account.AccountID] = account.Mailbox
		}
	}
	config.Employees = file.Employees
	return config, nil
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
