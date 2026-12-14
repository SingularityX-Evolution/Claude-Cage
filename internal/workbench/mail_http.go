package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// mailController owns the server-side integration. The frontend receives only
// sanitized message copies and sync statuses; it never sees the service
// address, bearer token, raw headers or the identity file.
type mailController struct {
	mu              sync.RWMutex
	realtime        bool
	configured      bool
	configErr       string
	service         mailWatchService
	streamService   mailStreamService
	bindingResolver mailBindingResolver
	streams         map[string]*mailAccountStream
	active          func(string) bool
	runCtx          context.Context
	running         bool
	tasks           *mailTaskStore
	identities      map[string]string
	identityErr     string
	testEntry       bool
	testAccounts    map[string]bool
	testErr         string
	messages        *mailMessageStore
}

func (s *Server) newMailController() *mailController {
	profile, lookup := s.profile, s.lookupEnv
	controller := &mailController{
		identities:   map[string]string{},
		testAccounts: map[string]bool{},
		streams:      map[string]*mailAccountStream{},
		messages:     newMailMessageStore(profile),
	}
	routes := s.privateServices()
	if config, err := loadMailWatchConfig(lookup); err != nil {
		controller.configErr = err.Error()
	} else {
		client := newMailWatchClient(config)
		base, _ := url.Parse(config.baseURL)
		if base != nil && isPrivateServiceName(base.Hostname()) {
			if !routes.endpoint(base, routes.mail) {
				controller.configErr = "邮件私有域名配置无效"
			} else if _, credErr := routes.validateCredentials(); credErr != nil && routes.dial == nil {
				controller.configErr = "Tailcat 私钥或节点地址配置无效"
			} else {
				client.http.Transport = routes.transport(routes.mail, tailcatMailRemotePort)
				controller.configured = true
			}
		} else if ssoConfigured(lookup) {
			controller.configErr = "员工邮箱必须使用 Tailcat"
		} else {
			controller.configured = true
		}
		if controller.configured && ssoConfigured(lookup) {
			// A stolen MailWatch bearer alone must not be able to mint employee grants.
			key, err := tailcatContents(filepath.Join(profile, "binding-resolver.key"))
			if err != nil || len(key) != 32 {
				controller.configErr = "缺少有效的员工身份签名密钥"
				controller.configured = false
			} else {
				client.resolverKey = key
			}
		}
		if controller.configured {
			controller.realtime = true
			controller.service = client
			controller.streamService = client
			controller.bindingResolver = client
			controller.tasks = newMailTaskStore(profile, controller.service)
		}
	}
	if mapping, err := s.mailIdentitySnapshot(); err != nil {
		if controller.bindingResolver == nil {
			controller.identityErr = err.Error()
		}
	} else {
		controller.identities = maps.Clone(mapping.Accounts)
		controller.testAccounts = mapping.TestAccounts
	}
	enabled, _ := lookup(mailTestEntryEnv)
	if enabled == "1" || strings.EqualFold(enabled, "true") {
		if len(controller.testAccounts) == 0 {
			controller.testErr = "隔离测试入口需要服务端配置测试账号"
		} else {
			controller.testEntry = true
		}
	}
	if controller.configured && controller.streamService != nil && controller.identityErr == "" {
		if !ssoConfigured(lookup) {
			for id, recipient := range controller.identities {
				if controller.testAccounts[id] && !controller.testEntry {
					continue
				}
				controller.streams[id] = newMailAccountStream(profile, id, recipient, controller.streamService, controller.messages)
			}
		}
		controller.active = func(id string) bool { _, err := s.mailAccount(id); return err == nil }
	}
	return controller
}

func (c *mailController) identityFor(accountID string) string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return strings.TrimSpace(c.identities[accountID])
}

func (c *mailController) findAccountIDForMailbox(mailbox string) string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := make([]string, 0, len(c.identities))
	for id, addr := range c.identities {
		if sameMailbox(addr, mailbox) && !(c.realtime && c.testAccounts[id] && !c.testEntry) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func (c *mailController) bindDynamic(ctx context.Context, profile, accountID, recipient, ssoEmail string) {
	if c == nil || !validClaudeID(accountID) || !validMailbox(recipient) {
		return
	}
	normRecipient := strings.ToLower(strings.TrimSpace(recipient))
	c.mu.Lock()
	if c.identities == nil {
		c.identities = map[string]string{}
	}
	c.identities[accountID] = normRecipient
	if c.streams == nil {
		c.streams = map[string]*mailAccountStream{}
	}
	var startStream *mailAccountStream
	if c.configured && c.streamService != nil {
		existing, ok := c.streams[accountID]
		epoch, _ := ctx.(*bindingEpoch)
		if ok && sameMailbox(existing.recipient, normRecipient) && existing.getSSOEmail() == ssoEmail && existing.epoch == epoch {
			existing.setSSOEmail(ssoEmail)
		} else {
			stream := newMailAccountStream(profile, accountID, normRecipient, c.streamService, c.messages)
			if ok && existing.stop != nil {
				existing.stop()
				if existing.epoch != nil && existing.epoch != epoch {
					existing.epoch.revoke()
				}
			}
			stream.life, stream.stop = context.WithCancel(ctx)
			stream.epoch = epoch
			stream.setSSOEmail(ssoEmail)
			c.streams[accountID] = stream
			if c.running && c.runCtx != nil {
				startStream = stream
			}
		}
	}
	runCtx := c.runCtx
	active := c.active
	c.mu.Unlock()
	if startStream != nil && runCtx != nil {
		go startStream.run(runCtx, func() bool {
			return active == nil || active(accountID)
		})
	}
}

func (c *mailController) run(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.running = true
	c.runCtx = ctx
	streams := make([]struct {
		id     string
		stream *mailAccountStream
	}, 0, len(c.streams))
	for id, stream := range c.streams {
		streams = append(streams, struct {
			id     string
			stream *mailAccountStream
		}{id: id, stream: stream})
	}
	active := c.active
	c.mu.Unlock()
	if c.realtime && len(streams) > 0 {
		var wg sync.WaitGroup
		for _, item := range streams {
			accountID := item.id
			accountStream := item.stream
			wg.Add(1)
			go func() {
				defer wg.Done()
				accountStream.run(ctx, func() bool {
					return active == nil || active(accountID)
				})
			}()
		}
		wg.Wait()
		return
	}
	if c.realtime || c.tasks == nil {
		return
	}
	c.tasks.run(ctx)
}

func (s *Server) mailController() *mailController {
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	if s.mailCtl == nil {
		s.mailCtl = s.newMailController()
	}
	return s.mailCtl
}

type mailAccountState struct {
	AccountID   string               `json:"account_id"`
	Label       string               `json:"label"`
	Number      uint32               `json:"number"`
	Mailbox     string               `json:"mailbox,omitempty"`
	TestAccount bool                 `json:"test_account,omitempty"`
	SyncStatus  string               `json:"sync_status,omitempty"`
	SyncError   string               `json:"sync_error,omitempty"`
	LastSyncAt  int64                `json:"last_sync_at,omitempty"`
	Task        *mailTaskState       `json:"task,omitempty"`
	Messages    []mailMessageSummary `json:"messages"`
}

type mailStateView struct {
	Realtime    bool               `json:"realtime"`
	Configured  bool               `json:"configured"`
	ConfigError string             `json:"config_error,omitempty"`
	IdentityErr string             `json:"identity_error,omitempty"`
	TestEntry   bool               `json:"test_entry"`
	TestError   string             `json:"test_error,omitempty"`
	Accounts    []mailAccountState `json:"accounts"`
}

// assignedMailboxForContext returns the normalized managed email assigned to
// accountID when the request context is authorized to see it. Never exposes
// another employee's mailbox or disabled test accounts.
func (s *Server) assignedMailboxForContext(ctx context.Context, accountID string) string {
	if !validClaudeID(accountID) {
		return ""
	}
	c := s.mailController()
	if c == nil || c.identityErr != "" {
		return ""
	}
	if c.realtime && c.testAccounts[accountID] && !c.testEntry {
		return ""
	}
	recipient := c.identityFor(accountID)
	if recipient == "" {
		return ""
	}
	if session, authenticated := ctx.Value(ssoEmployeeKey{}).(ssoSession); authenticated {
		if session.Subject == "" || !session.EmailVerified || session.Email == "" {
			return ""
		}
		if !session.authorized(accountID) || !sameMailbox(session.mailbox(accountID), recipient) {
			return ""
		}
		if ssoConfigured(s.lookupEnv) && (!s.remoteBindingActive() || session.binding == nil || session.binding.Err() != nil) {
			return ""
		}
	}
	return strings.ToLower(recipient)
}

func (s *Server) rememberLoginTab(tabID, accountID string) {
	if tabID == "" || !validClaudeID(accountID) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loginTabAccounts == nil {
		s.loginTabAccounts = map[string]string{}
	}
	if len(s.loginTabAccounts) >= 64 {
		clear(s.loginTabAccounts)
	}
	s.loginTabAccounts[tabID] = accountID
}

func (s *Server) loginTabAccount(tabID string) string {
	if tabID == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loginTabAccounts[tabID]
}

// resolveBrowserTabAccount resolves the managed Claude account ID associated
// with a browser tab. Only accounts authorized for ctx are returned.
func (s *Server) resolveBrowserTabAccount(ctx context.Context, tabID string, isLogin bool) string {
	if id := s.loginTabAccount(tabID); id != "" {
		if s.assignedMailboxForContext(ctx, id) != "" {
			return id
		}
		return ""
	}
	if !isLogin {
		return ""
	}
	// Fallback 1: active claude-login terminal belonging to an authorized account.
	var activeID string
	for _, session := range s.terminals.snapshot() {
		if session["kind"] != "claude-login" || session["closed"] != false {
			continue
		}
		id, _ := session["claude_account_id"].(string)
		if id == "" || s.assignedMailboxForContext(ctx, id) == "" {
			continue
		}
		if activeID != "" && activeID != id {
			activeID = ""
			break
		}
		activeID = id
	}
	if activeID != "" {
		return activeID
	}
	// Fallback 2: pending login account or sole authorized managed mailbox in ctx.
	c := s.mailController()
	if c == nil || c.identityErr != "" {
		return ""
	}
	s.claudeAccounts.mu.Lock()
	list, err := s.loadClaudeAccounts()
	s.claudeAccounts.mu.Unlock()
	if err == nil && list.PendingLogin != "" && s.assignedMailboxForContext(ctx, list.PendingLogin) != "" {
		return list.PendingLogin
	}
	var soleID string
	controller := c
	controller.mu.RLock()
	ids := make([]string, 0, len(controller.identities))
	for id := range controller.identities {
		ids = append(ids, id)
	}
	controller.mu.RUnlock()
	for _, id := range ids {
		if s.assignedMailboxForContext(ctx, id) == "" {
			continue
		}
		if soleID != "" && soleID != id {
			return ""
		}
		soleID = id
	}
	return soleID
}

func (s *Server) scopedMailAccount(r *http.Request, id string) bool {
	c := s.mailController()
	if c.realtime && c.testAccounts[id] && !c.testEntry {
		return false
	}
	session, authenticated := r.Context().Value(ssoEmployeeKey{}).(ssoSession)
	if !authenticated {
		return true
	}
	recipient := c.identityFor(id)
	if recipient == "" || session.Subject == "" || !session.EmailVerified || session.Email == "" {
		return false
	}
	if !session.authorized(id) || !sameMailbox(session.mailbox(id), recipient) {
		return false
	}
	if ssoConfigured(s.lookupEnv) && (!s.remoteBindingActive() || session.binding == nil || session.binding.Err() != nil) {
		return false
	}
	return true
}

func (s *Server) mailAccountRoute(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.scopedMailAccount(r, r.PathValue("id")) {
			employeeDenied(w)
			return
		}
		next(w, r)
	}
}

// Pin all reads to the authorized snapshot, including across a concurrent rebind.
func (c *mailController) recipient(r *http.Request, id string) string {
	if session, ok := r.Context().Value(ssoEmployeeKey{}).(ssoSession); ok {
		return session.mailbox(id)
	}
	return c.identityFor(id)
}
func (c *mailController) inbox(r *http.Request, id string) *mailMessageStore {
	if _, ok := r.Context().Value(ssoEmployeeKey{}).(ssoSession); ok || c.realtime {
		return c.messages.forRecipient(c.recipient(r, id))
	}
	return c.messages
}

func (s *Server) mailState(w http.ResponseWriter, r *http.Request) {
	controller := s.mailController()
	view := mailStateView{
		Realtime:    controller.realtime,
		Configured:  controller.configured,
		ConfigError: controller.configErr,
		IdentityErr: controller.identityErr,
		TestEntry:   controller.testEntry,
		TestError:   controller.testErr,
		Accounts:    []mailAccountState{},
	}
	s.claudeAccounts.mu.Lock()
	list, err := s.loadClaudeAccounts()
	s.claudeAccounts.mu.Unlock()
	if err != nil {
		http.Error(w, "无法读取账号列表", http.StatusConflict)
		return
	}
	for _, account := range list.Accounts {
		if !s.scopedMailAccount(r, account.ID) {
			continue
		}
		state := mailAccountState{
			AccountID:   account.ID,
			Label:       mailAccountLabel(account),
			Number:      account.Number,
			Mailbox:     controller.recipient(r, account.ID),
			TestAccount: controller.testAccounts[account.ID],
			Messages:    controller.inbox(r, account.ID).list(account.ID),
		}
		controller.mu.RLock()
		stream, ok := controller.streams[account.ID]
		controller.mu.RUnlock()
		if ok && sameMailbox(stream.recipient, state.Mailbox) {
			snap := stream.snapshot()
			state.SyncStatus = snap.Status
			state.SyncError = snap.Error
			state.LastSyncAt = snap.LastSyncAt
		} else if controller.configured && state.Mailbox == "" {
			state.SyncStatus = "unassigned"
		} else if !controller.configured {
			state.SyncStatus = "unconfigured"
		}
		if !controller.realtime && controller.tasks != nil {
			if task, ok := controller.tasks.state(account.ID); ok && sameMailbox(task.Recipient, state.Mailbox) {
				state.Task = &task
			}
		}
		view.Accounts = append(view.Accounts, state)
	}
	sort.SliceStable(view.Accounts, func(i, j int) bool {
		if view.Accounts[i].Number == view.Accounts[j].Number {
			return view.Accounts[i].AccountID < view.Accounts[j].AccountID
		}
		return view.Accounts[i].Number < view.Accounts[j].Number
	})
	jsonReply(w, view)
}

func mailAccountLabel(account claudeAccount) string {
	if label := strings.TrimSpace(account.Label); label != "" {
		return label
	}
	if account.Email != "" {
		return account.Email
	}
	if account.Number != 0 {
		return "Claude 账号 " + itoaUint32(account.Number)
	}
	return "Claude 账号"
}

func itoaUint32(value uint32) string {
	if value == 0 {
		return "0"
	}
	var digits [10]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[index:])
}

func (s *Server) mailCreateTask(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if !validClaudeID(accountID) {
		http.NotFound(w, r)
		return
	}
	var input struct{}
	if !readJSON(w, r, &input) {
		return
	}
	controller := s.mailController()
	if !controller.configured || controller.tasks == nil {
		http.Error(w, "邮件服务尚未配置", http.StatusServiceUnavailable)
		return
	}
	if controller.identityErr != "" {
		http.Error(w, controller.identityErr, http.StatusConflict)
		return
	}
	if controller.testAccounts[accountID] {
		http.Error(w, "测试账号不能用于生产邮件任务", http.StatusForbidden)
		return
	}
	mailbox := controller.recipient(r, accountID)
	if mailbox == "" {
		http.Error(w, "该账号尚未分配接收邮箱，请联系管理员", http.StatusForbidden)
		return
	}
	if _, err := s.mailAccount(accountID); err != nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if _, err := controller.tasks.create(ctx, accountID, mailbox, false); err != nil {
		mailWriteCreateError(w, err)
		return
	}
	state, _ := controller.tasks.state(accountID)
	mailJSONStatus(w, http.StatusCreated, state)
}

// mailCreateTestTask starts an isolated test task through the Mini service's
// POST /v1/test-tasks endpoint. The account and recipient come from the
// server-side test mapping; a task_id is accepted only for the older
// bind-known-ID compatibility path and is never required by the UI.
func (s *Server) mailCreateTestTask(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AccountID string `json:"account_id"`
		TaskID    string `json:"task_id,omitempty"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !ssoMailAccount(r, input.AccountID) {
		employeeDenied(w)
		return
	}
	controller := s.mailController()
	if !controller.testEntry {
		http.NotFound(w, r)
		return
	}
	if !controller.configured || controller.tasks == nil {
		http.Error(w, "邮件服务尚未配置", http.StatusServiceUnavailable)
		return
	}
	if !validClaudeID(input.AccountID) || input.TaskID != "" && !validMailTaskID(input.TaskID) {
		http.Error(w, "账号或测试任务编号无效", http.StatusBadRequest)
		return
	}
	if _, err := s.mailAccount(input.AccountID); err != nil {
		http.NotFound(w, r)
		return
	}
	if !controller.testAccounts[input.AccountID] {
		http.Error(w, "该账号不是服务端配置的测试账号", http.StatusForbidden)
		return
	}
	recipient := controller.recipient(r, input.AccountID)
	if recipient == "" {
		http.Error(w, "测试账号尚未分配服务端收件邮箱", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	created := false
	var err error
	if input.TaskID != "" {
		_, err = controller.tasks.bindExisting(ctx, input.AccountID, input.TaskID, recipient)
	} else {
		_, err = controller.tasks.create(ctx, input.AccountID, recipient, true)
		created = true
	}
	if err != nil {
		if created && (mailWatchStatus(err) == http.StatusNotFound || mailWatchStatus(err) == http.StatusMethodNotAllowed) {
			http.Error(w, "mini 尚未部署测试创建接口（POST /v1/test-tasks 返回 "+itoaInt(mailWatchStatus(err))+"）", http.StatusNotImplemented)
			return
		}
		mailWriteCreateError(w, err)
		return
	}
	state, _ := controller.tasks.state(input.AccountID)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	mailJSONStatus(w, status, state)
}

func itoaInt(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var digits [20]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		index--
		digits[index] = '-'
	}
	return string(digits[index:])
}

func mailWriteCreateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errMailWatchUnauthorized):
		http.Error(w, "邮件服务鉴权失败，请联系管理员检查服务凭据", http.StatusBadGateway)
	case errors.Is(err, errMailWatchUnavailable):
		http.Error(w, "邮件服务暂时不可用，请稍后重试", http.StatusServiceUnavailable)
	case errors.Is(err, errMailWatchRejected):
		http.Error(w, "邮件服务拒绝了任务请求", http.StatusUnprocessableEntity)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

// mailRetrySync triggers an immediate sync pass in realtime stream mode, or
// retries the original-body fetch in legacy task mode. The service URL, token,
// and raw headers stay server-side.
func (s *Server) mailRetrySync(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if !validClaudeID(accountID) {
		http.NotFound(w, r)
		return
	}
	var input struct{}
	if !readJSON(w, r, &input) {
		return
	}
	controller := s.mailController()
	if !controller.configured {
		http.Error(w, "邮件服务尚未配置", http.StatusServiceUnavailable)
		return
	}
	if _, err := s.mailAccount(accountID); err != nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mailSyncRequestTimeout)
	defer cancel()
	if controller.realtime {
		controller.mu.RLock()
		stream, ok := controller.streams[accountID]
		controller.mu.RUnlock()
		if ok && (!sameMailbox(stream.recipient, controller.recipient(r, accountID)) || stream.life != nil && stream.life.Err() != nil) {
			ok = false
		}
		if !ok {
			http.Error(w, "该账号尚未分配接收邮箱", http.StatusForbidden)
			return
		}
		_ = stream.syncAllCatchup(ctx)
		mailJSONStatus(w, http.StatusOK, stream.snapshot())
		return
	}
	if controller.tasks == nil {
		http.Error(w, "邮件服务尚未配置", http.StatusServiceUnavailable)
		return
	}
	state, err := controller.tasks.retrySync(ctx, accountID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	mailJSONStatus(w, http.StatusOK, state)
}

func (s *Server) mailMessageDetail(w http.ResponseWriter, r *http.Request) {
	accountID, messageID := r.PathValue("id"), r.PathValue("message")
	if !validClaudeID(accountID) || !validMailMessageID(messageID) {
		http.NotFound(w, r)
		return
	}
	if _, err := s.mailAccount(accountID); err != nil {
		http.NotFound(w, r)
		return
	}
	message, err := s.mailController().inbox(r, accountID).read(accountID, messageID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	jsonReply(w, message)
}

type mailBrowserTab struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Login         bool   `json:"login,omitempty"`
	Incognito     bool   `json:"incognito"`
	Title         string `json:"title,omitempty"`
	AccountID     string `json:"accountId,omitempty"`
	AssignedEmail string `json:"assignedEmail,omitempty"`
}

type mailOpenResult struct {
	Opened            bool            `json:"opened"`
	Tab               *mailBrowserTab `json:"tab,omitempty"`
	DesktopInstanceID string          `json:"desktop_instance_id,omitempty"`
}

func (s *Server) mailOpenLink(w http.ResponseWriter, r *http.Request) {
	accountID, messageID := r.PathValue("id"), r.PathValue("message")
	if !validClaudeID(accountID) || !validMailMessageID(messageID) {
		http.NotFound(w, r)
		return
	}
	var input struct {
		URL string `json:"url"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	link := safeMailWebURL(input.URL)
	if link == "" {
		http.Error(w, "只能打开邮件中的普通网页链接", http.StatusBadRequest)
		return
	}
	message, err := s.mailController().inbox(r, accountID).read(accountID, messageID)
	if err != nil {
		http.Error(w, "未找到这封邮件", http.StatusNotFound)
		return
	}
	allowed := false
	for _, candidate := range message.Links {
		if candidate == link {
			allowed = true
			break
		}
	}
	if !allowed {
		http.Error(w, "该链接不在这封邮件中", http.StatusBadRequest)
		return
	}
	account, err := s.mailAccount(accountID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	result := mailOpenResult{Opened: true}
	switch employee, scoped := scopedEmployee(r.Context()); {
	case s.mailLinkOpen != nil:
		err = s.mailLinkOpen(r.Context(), account, link)
	case scoped:
		if !s.op.TryLock() {
			requestError(w, errTerminalBusy)
			return
		}
		defer s.op.Unlock()
		account, err = s.employeeBrowserAccount(employee, accountID)
		if err != nil {
			http.Error(w, "无法准备账号独立浏览器："+err.Error(), http.StatusConflict)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 150*time.Second)
		defer cancel()
		err = s.openAccountBrowserPage(ctx, account, link)
		result.DesktopInstanceID = account.DesktopInstanceID
	default:
		result.Tab, err = s.openMailLinkInBrowser(r.Context(), accountID, link)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	jsonReply(w, result)
}

func (s *Server) openMailLinkInBrowser(parent context.Context, accountID, link string) (*mailBrowserTab, error) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	s.mu.Lock()
	ready, token := s.ready, s.credentials.Token
	s.mu.Unlock()
	if !ready {
		return nil, errors.New("请先启动工作环境")
	}
	if !s.op.TryLock() {
		return nil, errors.New("环境正在处理其他操作，请稍后重试")
	}
	defer s.op.Unlock()
	account, err := s.accountForRoute(accountID)
	if err != nil {
		return nil, err
	}
	if account.Source == "managed" && account.ProxyNodeID == "" {
		return nil, errors.New("账号需要独立代理网络")
	}
	input := map[string]string{"url": link, "account": account.ID}
	if env := account.Environment; env != nil {
		if env.RequireProxy && account.ProxyNodeID == "" {
			return nil, errors.New("account requires a proxy node")
		}
		input["language"] = env.Language
	}
	if account.ProxyNodeID != "" {
		if err := s.prepareAccountRoute(ctx, account); err != nil {
			return nil, err
		}
		input["route"] = account.ID
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	data, err := s.guestAPI(ctx, token, http.MethodPost, "/mail-open", payload)
	if err != nil {
		return nil, err
	}
	var tab mailBrowserTab
	if json.Unmarshal(data, &tab) != nil || tab.ID == "" {
		return nil, errors.New("Cage 浏览器未能打开邮件链接")
	}
	tab.Kind = "web"
	s.rememberLoginTab(tab.ID, account.ID)
	if assigned := s.assignedMailboxForContext(parent, account.ID); assigned != "" {
		tab.AccountID = account.ID
		tab.AssignedEmail = assigned
	}
	return &tab, nil
}

func (s *Server) mailAccount(accountID string) (claudeAccount, error) {
	s.claudeAccounts.mu.Lock()
	list, err := s.loadClaudeAccounts()
	s.claudeAccounts.mu.Unlock()
	if err != nil {
		return claudeAccount{}, err
	}
	account := list.find(accountID)
	if account == nil {
		return claudeAccount{}, errors.New("账号不存在")
	}
	return *account, nil
}

func mailJSONStatus(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "响应编码失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}
