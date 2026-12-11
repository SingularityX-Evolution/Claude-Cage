package workbench

import (
	"bytes"
	"context"
	"errors"
	"mime"
	"net/mail"
	"strings"
	"time"
)

// Body sync is a second, independent step after Local Mail Watch reports
// mail_received. It is deliberately bounded: one task-bound request per due
// task, exponential backoff for transient faults, no automatic retry for
// permanent faults, and a manual retry entry. The arrival state is never
// downgraded when the original cannot be fetched.
const (
	mailSyncPending = "pending"
	mailSyncSynced  = "synced"
	mailSyncFailed  = "failed"

	mailSyncMaxTransientAttempts = 8
	mailSyncMaxRetryDelay        = 5 * time.Minute
	mailSyncRequestTimeout       = 30 * time.Second
)

var errMailSyncNotReady = errors.New("the task has no received original yet")

func validMailSyncState(state string) bool {
	return state == "" || state == mailSyncPending || state == mailSyncSynced || state == mailSyncFailed
}

// syncLocked retries due original fetches. The caller already owns pollMu so a
// manual retry and the five-second poll cannot double-fetch the same task.
func (m *mailTaskStore) syncLocked(ctx context.Context) {
	if m.service == nil || m.messages == nil {
		return
	}
	m.mu.Lock()
	if m.loadErr != nil {
		m.mu.Unlock()
		return
	}
	now := m.now().UnixMilli()
	due := make([]mailTask, 0, len(m.tasks))
	for _, task := range m.tasks {
		if task.Status != "mail_received" || task.Sync == mailSyncSynced || task.Sync == mailSyncFailed || task.SyncNextAt > now {
			continue
		}
		due = append(due, task)
	}
	m.mu.Unlock()
	for _, task := range due {
		if ctx.Err() != nil {
			return
		}
		m.syncTask(ctx, task)
	}
}

// retrySync clears a bounded failure and fetches once now. It is the manual,
// operator-controlled retry path behind the UI button.
func (m *mailTaskStore) retrySync(ctx context.Context, accountID string) (mailTaskState, error) {
	if m.service == nil || m.messages == nil {
		return mailTaskState{}, errors.New("邮件服务尚未配置")
	}
	m.pollMu.Lock()
	defer m.pollMu.Unlock()
	m.mu.Lock()
	task, ok := m.tasks[accountID]
	if !ok {
		m.mu.Unlock()
		return mailTaskState{}, errors.New("该账号没有邮件任务")
	}
	if task.Status != "mail_received" {
		m.mu.Unlock()
		return mailTaskState{}, errors.New("邮件尚未到达，暂时没有可同步的原件")
	}
	task.Sync = mailSyncPending
	task.SyncKind = ""
	task.SyncFailure = ""
	task.SyncAttempts = 0
	task.SyncNextAt = 0
	m.tasks[accountID] = task
	_ = m.saveLocked()
	m.mu.Unlock()
	m.syncTask(ctx, task)
	state, ok := m.state(accountID)
	if !ok {
		return mailTaskState{}, errors.New("该账号没有邮件任务")
	}
	return state, nil
}

func (m *mailTaskStore) syncTask(ctx context.Context, task mailTask) {
	if m.service == nil || m.messages == nil {
		return
	}
	requestCtx, cancel := context.WithTimeout(ctx, mailSyncRequestTimeout)
	defer cancel()
	original, err := m.service.Original(requestCtx, task.ID)
	if err == nil {
		err = validateMailOriginal(task, original)
	}
	if err == nil {
		_, err = m.messages.writeOriginal(task.AccountID, original.SHA256, original.Data)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.tasks[task.AccountID]
	if !ok || current.ID != task.ID || current.Status != "mail_received" {
		return
	}
	now := m.now().UnixMilli()
	if err == nil {
		current.Sync = mailSyncSynced
		current.SyncKind = ""
		current.SyncFailure = ""
		current.SyncAttempts = 0
		current.SyncNextAt = 0
		current.OriginalID = original.SHA256
		current.CheckedAt = now
		m.tasks[task.AccountID] = current
		_ = m.saveLocked()
		return
	}
	current.SyncAttempts++
	kind, notice, permanent := classifyMailSyncError(err)
	current.SyncKind = kind
	current.SyncFailure = notice
	current.CheckedAt = now
	if permanent || current.SyncAttempts >= mailSyncMaxTransientAttempts {
		current.Sync = mailSyncFailed
		current.SyncNextAt = 0
	} else {
		current.Sync = mailSyncPending
		current.SyncNextAt = now + mailSyncBackoff(current.SyncAttempts).Milliseconds()
	}
	m.tasks[task.AccountID] = current
	_ = m.saveLocked()
}

// validateMailOriginal re-checks the boundary the trusted service promises:
// the raw message is valid MIME, addressed to exactly the task recipient, and
// classified into the same folder. A mismatched message is never stored.
func validateMailOriginal(task mailTask, original mailOriginal) error {
	if !sameMailbox(original.Recipient, task.Recipient) || !strings.EqualFold(original.Folder, task.Folder) {
		return errMailOriginalInvalid
	}
	if len(original.Data) == 0 || len(original.Data) > mailOriginalMaxBytes {
		return errMailOriginalTooLarge
	}
	if !validMailMessageID(original.SHA256) {
		return errMailOriginalInvalid
	}
	message, err := mail.ReadMessage(bytes.NewReader(original.Data))
	if err != nil {
		return errMailOriginalInvalid
	}
	if raw := message.Header.Get("Content-Type"); strings.TrimSpace(raw) != "" {
		mediaType, _, err := mime.ParseMediaType(raw)
		if err != nil || mediaType == "" {
			return errMailOriginalInvalid
		}
		if strings.HasPrefix(mediaType, "multipart/") && !strings.Contains(raw, "boundary=") {
			return errMailOriginalInvalid
		}
	}
	recipients, err := mail.ParseAddressList(decodeMailHeader(message.Header.Get("To")))
	if err != nil || len(recipients) != 1 || !sameMailbox(recipients[0].Address, task.Recipient) {
		return errMailOriginalInvalid
	}
	if _, err := parseMailMessage("", original.SHA256, original.Data, time.Unix(0, 0)); err != nil {
		return errMailOriginalInvalid
	}
	return nil
}

func classifyMailSyncError(err error) (kind, notice string, permanent bool) {
	switch {
	case errors.Is(err, errMailWatchUnauthorized):
		return "unauthorized", "邮件服务鉴权失败，原件未同步；请联系管理员检查服务凭据", true
	case errors.Is(err, errMailOriginalForbidden):
		return "forbidden", "邮件服务拒绝读取原件；需要为集中 Gmail 授予 gmail.readonly 权限", true
	case errors.Is(err, errMailOriginalTooLarge):
		return "too_large", "邮件原件超过自动同步大小上限，未保存", true
	case errors.Is(err, errMailOriginalInvalid), errors.Is(err, errMailWatchRejected):
		return "invalid", "邮件原件校验失败（MIME、收件人或摘要不一致），未保存", true
	case errors.Is(err, errMailWatchUnavailable):
		return "unavailable", "邮件服务暂时不可用，稍后自动重试同步正文", false
	case mailWatchStatus(err) == 404 || mailWatchStatus(err) == 409:
		return "not_ready", "服务端暂时没有该任务的原件记录，稍后自动重试", false
	default:
		return "rejected", "邮件服务拒绝了原件请求，稍后自动重试", false
	}
}

func mailSyncBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 6 {
		attempt = 6
	}
	delay := time.Duration(1<<uint(attempt-1)) * 5 * time.Second
	if delay > mailSyncMaxRetryDelay {
		return mailSyncMaxRetryDelay
	}
	return delay
}
