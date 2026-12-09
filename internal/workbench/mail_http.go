package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// mailController owns the server-side integration. The frontend receives only
// task states and sanitized message copies; it never sees the service address,
// bearer token, raw headers or the identity file.
type mailController struct {
	configured    bool
	configErr     string
	service       mailWatchService
	tasks         *mailTaskStore
	identities    map[string]string
	identityErr   string
	testEntry     bool
	testRecipient string
	testErr       string
	messages      *mailMessageStore
}

func newMailController(profile string, lookup func(string) (string, bool)) *mailController {
	controller := &mailController{
		identities: map[string]string{},
		messages:   newMailMessageStore(profile),
	}
	if config, err := loadMailWatchConfig(lookup); err != nil {
		controller.configErr = err.Error()
	} else {
		controller.configured = true
		controller.service = newMailWatchClient(config)
		controller.tasks = newMailTaskStore(profile, controller.service)
	}
	if identities, err := loadMailIdentities(profile); err != nil {
		controller.identityErr = err.Error()
	} else {
		controller.identities = identities
	}
	if lookup != nil {
		enabled, _ := lookup(mailTestEntryEnv)
		if enabled == "1" || strings.EqualFold(enabled, "true") {
			recipient, _ := lookup(mailTestRecipientEnv)
			recipient = strings.TrimSpace(recipient)
			if validMailbox(recipient) {
				controller.testEntry = true
				controller.testRecipient = recipient
			} else {
				controller.testErr = "隔离测试入口缺少已配置的测试收件人"
			}
		}
	}
	return controller
}

func (c *mailController) run(ctx context.Context) {
	if c == nil || c.tasks == nil {
		return
	}
	c.tasks.run(ctx)
}

func (s *Server) mailController() *mailController {
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	if s.mailCtl == nil {
		s.mailCtl = newMailController(s.profile, os.LookupEnv)
	}
	return s.mailCtl
}

type mailAccountState struct {
	AccountID string               `json:"account_id"`
	Label     string               `json:"label"`
	Number    uint32               `json:"number"`
	Mailbox   string               `json:"mailbox,omitempty"`
	Task      *mailTaskState       `json:"task,omitempty"`
	Messages  []mailMessageSummary `json:"messages"`
}

type mailStateView struct {
	Configured  bool               `json:"configured"`
	ConfigError string             `json:"config_error,omitempty"`
	IdentityErr string             `json:"identity_error,omitempty"`
	TestEntry   bool               `json:"test_entry"`
	TestError   string             `json:"test_error,omitempty"`
	Accounts    []mailAccountState `json:"accounts"`
}

func (s *Server) mailState(w http.ResponseWriter, r *http.Request) {
	controller := s.mailController()
	view := mailStateView{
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
		state := mailAccountState{
			AccountID: account.ID,
			Label:     mailAccountLabel(account),
			Number:    account.Number,
			Mailbox:   controller.identities[account.ID],
			Messages:  controller.messages.list(account.ID),
		}
		if controller.tasks != nil {
			if task, ok := controller.tasks.state(account.ID); ok {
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
	mailbox := controller.identities[accountID]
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

func (s *Server) mailCreateTestTask(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AccountID string `json:"account_id"`
	}
	if !readJSON(w, r, &input) {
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
	if !validClaudeID(input.AccountID) {
		http.Error(w, "账号标识无效", http.StatusBadRequest)
		return
	}
	if _, err := s.mailAccount(input.AccountID); err != nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if _, err := controller.tasks.create(ctx, input.AccountID, controller.testRecipient, true); err != nil {
		mailWriteCreateError(w, err)
		return
	}
	state, _ := controller.tasks.state(input.AccountID)
	mailJSONStatus(w, http.StatusCreated, state)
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
	message, err := s.mailController().messages.read(accountID, messageID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	jsonReply(w, message)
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
	message, err := s.mailController().messages.read(accountID, messageID)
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
	if !account.BrowserProfile {
		http.Error(w, "该账号尚未配置独立浏览器，无法打开邮件链接", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.openMailLink(ctx, account, link); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	jsonReply(w, map[string]bool{"opened": true})
}

func (s *Server) openMailLink(ctx context.Context, account claudeAccount, link string) error {
	if s.mailLinkOpen != nil {
		return s.mailLinkOpen(ctx, account, link)
	}
	return s.openAccountBrowserPage(ctx, account, link)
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
