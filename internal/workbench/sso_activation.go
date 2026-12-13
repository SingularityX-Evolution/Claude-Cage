package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	claudeActivationCacheTTL        = 15 * time.Second
	claudeNotActivatedErrorCode     = "claude_account_not_activated"
	claudeNotActivatedErrorMessage  = "Claude 账号暂未激活，请联系管理员"
	claudeUnreachableErrorMessage   = "暂时无法连接账号激活校验服务，请检查网络或稍后重试"
)

type claudeActivationView struct {
	Status      string `json:"status"`
	Activated   bool   `json:"activated"`
	SSOEmail    string `json:"ssoEmail"`
	ClaudeEmail string `json:"claudeEmail,omitempty"`
	CheckedAt   string `json:"checkedAt"`
	Error       string `json:"error,omitempty"`
}

type ssoActivationEntry struct {
	view      claudeActivationView
	expiresAt time.Time
}

type ssoActivationCache struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	entries map[string]ssoActivationEntry
}

func newSSOActivationCache() *ssoActivationCache {
	return &ssoActivationCache{
		now:     time.Now,
		ttl:     claudeActivationCacheTTL,
		entries: map[string]ssoActivationEntry{},
	}
}

func (c *ssoActivationCache) clock() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *ssoActivationCache) get(email string) (claudeActivationView, bool) {
	if c == nil {
		return claudeActivationView{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[email]
	if !ok || !c.clock().Before(entry.expiresAt) {
		delete(c.entries, email)
		return claudeActivationView{}, false
	}
	return entry.view, true
}

func (c *ssoActivationCache) put(email string, view claudeActivationView) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ttl := c.ttl
	if ttl <= 0 {
		ttl = claudeActivationCacheTTL
	}
	c.entries[email] = ssoActivationEntry{
		view:      view,
		expiresAt: c.clock().Add(ttl),
	}
}

func (c *ssoActivationCache) delete(email string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, email)
	c.mu.Unlock()
}

func (s *Server) remoteBindingResolver() mailBindingResolver {
	c := s.mailController()
	if c == nil || !c.configured || c.bindingResolver == nil {
		return nil
	}
	return c.bindingResolver
}

func (s *Server) remoteBindingActive() bool {
	return s.remoteBindingResolver() != nil
}

func (s *Server) resolveClaudeActivation(ctx context.Context, ssoEmail string, force bool) claudeActivationView {
	email := strings.ToLower(strings.TrimSpace(ssoEmail))
	service := s.ssoService()
	now := time.Now().UTC()
	if service != nil && service.activations != nil {
		now = service.activations.clock().UTC()
	}
	checkedAt := now.Format(time.RFC3339)
	resolver := s.remoteBindingResolver()
	if resolver == nil {
		return claudeActivationView{
			Status:    "active",
			Activated: true,
			SSOEmail:  email,
			CheckedAt: checkedAt,
		}
	}
	if !validMailbox(email) {
		return claudeActivationView{
			Status:    "unactivated",
			Activated: false,
			SSOEmail:  email,
			CheckedAt: checkedAt,
		}
	}
	if !force && service != nil && service.activations != nil {
		if cached, ok := service.activations.get(email); ok {
			return cached
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	res, err := resolver.ResolveBinding(callCtx, email)
	if err != nil {
		if service != nil && service.activations != nil {
			service.activations.delete(email)
		}
		return claudeActivationView{
			Status:    "unreachable",
			Activated: false,
			SSOEmail:  email,
			CheckedAt: checkedAt,
			Error:     claudeUnreachableErrorMessage,
		}
	}
	var view claudeActivationView
	if res.Activated && validMailbox(res.ClaudeEmail) {
		view = claudeActivationView{
			Status:      "active",
			Activated:   true,
			SSOEmail:    email,
			ClaudeEmail: strings.ToLower(strings.TrimSpace(res.ClaudeEmail)),
			CheckedAt:   checkedAt,
		}
	} else {
		status := "unactivated"
		if strings.EqualFold(strings.TrimSpace(res.Reason), "disabled") {
			status = "disabled"
		}
		view = claudeActivationView{
			Status:    status,
			Activated: false,
			SSOEmail:  email,
			CheckedAt: checkedAt,
		}
	}
	if service != nil && service.activations != nil {
		service.activations.put(email, view)
	}
	return view
}

// ensureBoundManagedAccount reuses an existing local managed Claude account
// mapped to claudeEmail (preserving login credentials and history), or creates
// a new managed account using the team environment policy on a fresh computer.
func (s *Server) ensureBoundManagedAccount(ssoEmail, claudeEmail string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(claudeEmail))
	sso := strings.ToLower(strings.TrimSpace(ssoEmail))
	if !validMailbox(email) {
		return "", errMailWatchRejected
	}

	c := s.mailController()
	var mappedID string
	if c != nil {
		mappedID = c.findAccountIDForMailbox(email)
	}

	s.claudeAccounts.mu.Lock()
	list, err := s.loadClaudeAccounts()
	if err != nil {
		s.claudeAccounts.mu.Unlock()
		return "", err
	}
	var accountID string
	if mappedID != "" {
		if a := list.find(mappedID); a != nil && a.Source == "managed" {
			accountID = a.ID
		}
	}
	if accountID == "" {
		for _, a := range list.Accounts {
			if a.Source == "managed" && sameMailbox(a.Email, email) {
				accountID = a.ID
				break
			}
		}
	}
	if accountID == "" {
		env, node, envErr := s.initialAccountEnvironment("")
		if envErr != nil {
			env = nil
			node = ""
		}
		id := randomToken()[:24]
		list.LastNumber++
		label := strings.SplitN(email, "@", 2)[0]
		if label == "" {
			label = "Claude"
		}
		list.Accounts = append(list.Accounts, claudeAccount{
			ID:           id,
			Number:       list.LastNumber,
			Label:        label,
			Source:       "managed",
			Enabled:      true,
			Status:       "signed_out",
			CodeUnlinked: true,
			Environment:  env,
			ProxyNodeID:  node,
		})
		if saveErr := s.saveClaudeAccounts(list); saveErr != nil {
			s.claudeAccounts.mu.Unlock()
			return "", saveErr
		}
		accountID = id
	}
	s.claudeAccounts.mu.Unlock()

	if c != nil {
		c.bindDynamic(s.lifetimeContext(), s.profile, accountID, email, sso)
	}
	return accountID, nil
}

// syncSessionWithActivation evaluates live mac-mini activation for session and
// updates the session's authorized accounts. When unactivated, disabled, or
// unreachable, session.Accounts is strictly cleared with zero local fallback.
func (s *Server) syncSessionWithActivation(ctx context.Context, token string, session ssoSession, force bool) (ssoSession, claudeActivationView) {
	if !s.remoteBindingActive() {
		var firstMailbox string
		for _, mailbox := range session.Accounts {
			firstMailbox = mailbox
			break
		}
		return session, claudeActivationView{
			Status:      "active",
			Activated:   true,
			SSOEmail:    session.Email,
			ClaudeEmail: firstMailbox,
			CheckedAt:   time.Now().UTC().Format(time.RFC3339),
		}
	}
	activation := s.resolveClaudeActivation(ctx, session.Email, force)
	service := s.ssoService()
	if !activation.Activated {
		session.Accounts = map[string]string{}
		if service != nil && token != "" {
			service.sessions.updateAccounts(token, session.Accounts)
		}
		return session, activation
	}
	accountID, err := s.ensureBoundManagedAccount(session.Email, activation.ClaudeEmail)
	if err != nil {
		// Fail closed if the bound managed account cannot be prepared.
		session.Accounts = map[string]string{}
		if service != nil && token != "" {
			service.sessions.updateAccounts(token, session.Accounts)
		}
		activation.Activated = false
		activation.Status = "unreachable"
		activation.ClaudeEmail = ""
		activation.Error = claudeUnreachableErrorMessage
		return session, activation
	}
	session.Accounts = map[string]string{accountID: activation.ClaudeEmail}
	if service != nil && token != "" {
		service.sessions.updateAccounts(token, session.Accounts)
	}
	return session, activation
}

func isAllowedWhileUnactivated(r *http.Request) bool {
	if isSSOBootstrapPath(r.URL.Path) || r.URL.Path == "/api/sso/refresh-binding" {
		return true
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/account" {
		return true
	}
	switch r.URL.Path {
	case "/api/client/about", "/api/client/language", "/api/client/notifications":
		return true
	}
	return false
}

func writeClaudeNotActivated(w http.ResponseWriter, activation claudeActivationView) {
	msg := claudeNotActivatedErrorMessage
	if activation.Status == "unreachable" {
		msg = claudeUnreachableErrorMessage
	}
	payload, _ := json.Marshal(map[string]any{
		"error":  msg,
		"code":   claudeNotActivatedErrorCode,
		"status": activation.Status,
	})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(append(payload, '\n'))
}

func (s *Server) ssoRefreshBinding(w http.ResponseWriter, r *http.Request) {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		http.NotFound(w, r)
		return
	}
	cookie, err := r.Cookie(s.ssoCookieName())
	if err != nil {
		w.Header().Set("X-Cage-SSO", "required")
		http.Error(w, "请先使用飞书登录", http.StatusUnauthorized)
		return
	}
	session, ok := service.sessions.get(cookie.Value)
	if !ok {
		w.Header().Set("X-Cage-SSO", "required")
		http.Error(w, "请先使用飞书登录", http.StatusUnauthorized)
		return
	}
	session, activation := s.syncSessionWithActivation(r.Context(), cookie.Value, session, true)
	view := ssoStatusView{
		Enabled:          true,
		Authenticated:    true,
		ClaudeActivation: &activation,
		Employee:         buildSSOEmployeeView(session),
	}
	jsonReply(w, view)
}
