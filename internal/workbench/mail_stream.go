package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
)

const (
	mailCursorsDirName     = "cursors"
	mailCursorFileVersion  = 1
	mailStreamBatchLimit   = 50
	mailStreamLongPollWait = 5 * time.Second
	mailStreamBaseRetry    = 2 * time.Second
	mailStreamMaxRetry     = 60 * time.Second
)

type mailCursorRecord struct {
	Version    int    `json:"version"`
	AccountID  string `json:"account_id"`
	Recipient  string `json:"recipient"`
	LastSeq    int64  `json:"last_seq"`
	LastSyncAt int64  `json:"last_sync_at,omitempty"`
}

type mailStreamStatus struct {
	Status     string `json:"sync_status,omitempty"`
	Error      string `json:"sync_error,omitempty"`
	LastSyncAt int64  `json:"last_sync_at,omitempty"`
	LastSeq    int64  `json:"-"`
}

type mailAccountStream struct {
	epoch     *bindingEpoch
	life      context.Context
	stop      context.CancelFunc
	accountID string
	recipient string
	cursorDir string
	service   mailStreamService
	messages  *mailMessageStore
	now       func() time.Time
	longPoll  time.Duration

	syncMu sync.Mutex // serializes sync passes for this single account

	mu         sync.RWMutex
	ssoEmail   string
	loaded     bool
	lastSeq    int64
	lastSyncAt int64
	status     string
	lastErr    string
}

func (s *mailAccountStream) setSSOEmail(email string) {
	s.mu.Lock()
	s.ssoEmail = strings.ToLower(strings.TrimSpace(email))
	s.mu.Unlock()
}

func (s *mailAccountStream) getSSOEmail() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ssoEmail
}

func newMailAccountStream(profile, accountID, recipient string, service mailStreamService, messages *mailMessageStore) *mailAccountStream {
	return &mailAccountStream{
		accountID: accountID,
		recipient: strings.ToLower(strings.TrimSpace(recipient)),
		cursorDir: filepath.Join(profile, mailMessageDirName, mailCursorsDirName, mailboxPartition(recipient)),
		service:   service,
		messages:  messages.forRecipient(recipient),
		now:       time.Now,
		longPoll:  mailStreamLongPollWait,
		status:    "syncing",
	}
}

func (s *mailAccountStream) cursorPath() string {
	return filepath.Join(s.cursorDir, s.accountID+".json")
}

func (s *mailAccountStream) loadCursorLocked() error {
	if s.loaded {
		return nil
	}
	path := s.cursorPath()
	err := host.CheckPrivateFile(path)
	if os.IsNotExist(err) {
		s.loaded = true
		return nil
	}
	if err != nil {
		return errors.New("无法读取邮箱同步游标")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return errors.New("无法读取邮箱同步游标")
	}
	var rec mailCursorRecord
	if json.Unmarshal(data, &rec) != nil || rec.Version != mailCursorFileVersion || rec.AccountID != s.accountID || rec.LastSeq < 0 {
		return errors.New("邮箱同步游标已损坏")
	}
	// If the account was reassigned to a different mailbox, reset cursor to backfill cleanly.
	if sameMailbox(rec.Recipient, s.recipient) {
		s.lastSeq = rec.LastSeq
		s.lastSyncAt = rec.LastSyncAt
	} else {
		s.lastSeq = 0
		s.lastSyncAt = 0
	}
	s.loaded = true
	return nil
}

func (s *mailAccountStream) saveCursorLocked() error {
	if err := host.EnsurePrivateDir(s.cursorDir); err != nil {
		return errors.New("无法创建邮箱游标目录")
	}
	rec := mailCursorRecord{
		Version:    mailCursorFileVersion,
		AccountID:  s.accountID,
		Recipient:  s.recipient,
		LastSeq:    s.lastSeq,
		LastSyncAt: s.lastSyncAt,
	}
	return writePrivate(s.cursorPath(), rec)
}

func (s *mailAccountStream) snapshot() mailStreamStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return mailStreamStatus{
		Status:     s.status,
		Error:      s.lastErr,
		LastSyncAt: s.lastSyncAt,
		LastSeq:    s.lastSeq,
	}
}

func (s *mailAccountStream) hasLocalOriginal(sha256Hex string) bool {
	if s.messages == nil || !validMailMessageID(sha256Hex) {
		return false
	}
	dir, err := s.messages.accountDir(s.accountID)
	if err != nil {
		return false
	}
	info, err := os.Lstat(filepath.Join(dir, sha256Hex+".eml"))
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Size() > 0
}

// Always sample the current grant immediately before the request. Never
// hold an epoch or stream lock across network I/O or while taking the slot.
func (s *mailAccountStream) requestContext(ctx context.Context) (context.Context, error) {
	if s.life != nil && s.life.Err() != nil || ctx.Err() != nil {
		return nil, context.Canceled
	}
	if e := s.epoch; e != nil {
		e.mu.RLock()
		defer e.mu.RUnlock()
		if e.Err() != nil || e.grant == "" || !sameMailbox(e.mailbox, s.recipient) ||
			(e.subject != "" && !sameMailbox(e.subject, mailWatchSSOEmail(ctx))) {
			return nil, context.Canceled
		}
		ctx = context.WithValue(ctx, mailGrantKey{}, e.grant)
	}
	return ctx, nil
}

// Pages and originals share the same single retry budget. refresh resolves
// under the subject slot and rejects replacement epochs, even for the same
// mailbox. Never replay a rejected grant or move a cursor on failed renewal.
func withMailGrant[T any](s *mailAccountStream, ctx context.Context, request func(context.Context) (T, error)) (T, error) {
	var zero T
	call, err := s.requestContext(ctx)
	if err != nil {
		return zero, err
	}
	result, err := request(call)
	if !mailAuthorizationFailure(err) || s.epoch == nil || s.epoch.refresh == nil || !s.epoch.refresh(ctx) {
		return result, err
	}
	retry, checkErr := s.requestContext(ctx)
	if checkErr != nil {
		return zero, checkErr
	}
	if retry.Value(mailGrantKey{}) == call.Value(mailGrantKey{}) {
		return zero, err
	}
	return request(retry)
}

func (s *mailAccountStream) fetchOriginal(ctx context.Context, id string) (mailOriginal, error) {
	return withMailGrant(s, ctx, func(call context.Context) (mailOriginal, error) {
		call, cancel := context.WithTimeout(call, mailSyncRequestTimeout)
		defer cancel()
		orig, err := s.service.MailboxOriginal(call, s.recipient, id)
		if err == nil {
			err = call.Err()
		}
		return orig, err
	})
}

// Publish one event (or an empty page) under the revocation barrier.
// Lock order is epoch -> sessions -> stream. No controller or slot calls here.
func (s *mailAccountStream) publish(ctx context.Context, seq int64, orig *mailOriginal, last bool, notice string) error {
	nowMS := s.now().UnixMilli()
	if e := s.epoch; e != nil {
		e.mu.RLock()
		defer e.mu.RUnlock()
		if e.Err() != nil || e.grant == "" {
			return context.Canceled
		}
		if e.sessions != nil {
			e.sessions.mu.Lock()
			defer e.sessions.mu.Unlock()
			if !e.liveSessionLocked() {
				return context.Canceled
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.life != nil && s.life.Err() != nil {
		return context.Canceled
	}
	if orig != nil {
		if _, err := s.messages.writeOriginal(s.accountID, orig.SHA256, orig.Data); err != nil {
			return err
		}
		if ctx.Err() != nil || s.life != nil && s.life.Err() != nil {
			return context.Canceled
		}
	}
	prevSeq, prevTime := s.lastSeq, s.lastSyncAt
	s.lastSeq, s.lastSyncAt = seq, nowMS
	if err := s.saveCursorLocked(); err != nil {
		s.lastSeq, s.lastSyncAt = prevSeq, prevTime
		return err
	}
	if last {
		s.status, s.lastErr = "connected", notice
	}
	return nil
}

// syncOnce fetches at most one batch of events (with optional long-poll wait),
// downloads and verifies every missing .eml original into 0600 storage, and
// persists the cursor atomically after each event.
func (s *mailAccountStream) syncOnce(ctx context.Context, wait time.Duration) (hasMore bool, err error) {
	if s.service == nil || s.messages == nil {
		return false, errors.New("邮件服务尚未配置")
	}
	if s.life != nil {
		linked, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(s.life, cancel)
		defer stop()
		ctx = linked
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	s.mu.Lock()
	if loadErr := s.loadCursorLocked(); loadErr != nil {
		s.status = "error"
		s.lastErr = loadErr.Error()
		s.mu.Unlock()
		return false, loadErr
	}
	afterSeq := s.lastSeq
	ssoEmail := s.ssoEmail
	s.mu.Unlock()

	ctx = withMailWatchSSOEmail(ctx, ssoEmail)
	page, err := withMailGrant(s, ctx, func(call context.Context) (mailEventPage, error) {
		return s.service.MailboxEvents(call, s.recipient, afterSeq, mailStreamBatchLimit, wait)
	})
	if err != nil {
		notice, permanent := classifyStreamSyncError(err)
		s.mu.Lock()
		if permanent {
			s.status = "error"
		} else {
			s.status = "retrying"
		}
		s.lastErr = notice
		s.mu.Unlock()
		return false, err
	}

	if len(page.Events) == 0 {
		if err := s.publish(ctx, afterSeq, nil, true, ""); err != nil {
			return false, err
		}
	}
	var eventNotice string
	for i, ev := range page.Events {
		var pending *mailOriginal
		if !s.hasLocalOriginal(ev.SHA256) {
			orig, fetchErr := s.fetchOriginal(ctx, ev.SHA256)
			if fetchErr == nil {
				fetchErr = validateManagedOriginal(s.recipient, ev.Folder, orig)
				if ev.SHA256 != orig.SHA256 || !sameMailbox(ev.Recipient, s.recipient) {
					fetchErr = errMailOriginalInvalid
				}
			}
			if fetchErr != nil {
				notice, permanent := classifyStreamSyncError(fetchErr)
				if !permanent && mailWatchStatus(fetchErr) != 404 {
					s.mu.Lock()
					s.status, s.lastErr = "retrying", notice
					s.mu.Unlock()
					return false, fetchErr
				}
				// Only malformed, oversized or missing originals can be skipped.
				eventNotice = notice
			} else {
				pending = &orig
			}
		}
		if err := s.publish(ctx, ev.Seq, pending, i == len(page.Events)-1, eventNotice); err != nil {
			return false, err
		}
	}
	return page.HasMore, nil
}

// syncAllCatchup drains any backlog immediately without waiting on long-poll.
func (s *mailAccountStream) syncAllCatchup(ctx context.Context) error {
	for range 20 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		more, err := s.syncOnce(ctx, 0)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
	return nil
}

func (s *mailAccountStream) run(ctx context.Context, active func() bool) {
	if s.life != nil {
		linked, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(s.life, cancel)
		defer stop()
		ctx = linked
	}
	delay := mailStreamBaseRetry
	caughtUp := false
	for ctx.Err() == nil {
		if active != nil && !active() {
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		wait := time.Duration(0)
		if caughtUp {
			wait = s.longPoll
		}
		more, err := s.syncOnce(ctx, wait)
		if err != nil {
			caughtUp = false
			if ctx.Err() != nil {
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			delay = min(delay*2, mailStreamMaxRetry)
			continue
		}
		delay = mailStreamBaseRetry
		if more {
			caughtUp = false
			continue
		}
		caughtUp = true
		if s.longPoll <= 0 {
			timer := time.NewTimer(mailStreamBaseRetry)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

// validateManagedOriginal enforces the same single-recipient MIME and digest
// boundary on stream-synced originals as task-synced originals.
func validateManagedOriginal(recipient, folder string, original mailOriginal) error {
	if !sameMailbox(original.Recipient, recipient) {
		return errMailOriginalInvalid
	}
	if folder != "" && !strings.EqualFold(original.Folder, folder) {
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
	if err != nil || len(recipients) != 1 || !sameMailbox(recipients[0].Address, recipient) {
		return errMailOriginalInvalid
	}
	if _, err := parseMailMessage("", original.SHA256, original.Data, time.Unix(0, 0)); err != nil {
		return errMailOriginalInvalid
	}
	return nil
}

func classifyStreamSyncError(err error) (notice string, permanent bool) {
	switch {
	case errors.Is(err, errMailWatchUnauthorized):
		return "邮件服务鉴权失败，请联系管理员检查服务凭据", false
	case errors.Is(err, errMailOriginalForbidden):
		return "邮件服务拒绝访问该受管邮箱，请检查白名单与权限配置", false
	case errors.Is(err, errMailOriginalTooLarge):
		return "部分邮件原件超过大小上限，已跳过", true
	case errors.Is(err, errMailOriginalInvalid):
		return "部分邮件原件校验未通过，已跳过", true
	case errors.Is(err, errMailWatchUnavailable):
		return "邮件服务暂时不可用，正在自动重连", false
	default:
		return "邮件同步遇到临时错误，正在自动重试", false
	}
}
