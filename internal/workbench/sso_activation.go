package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	claudeNotActivatedErrorCode    = "claude_account_not_activated"
	claudeNotActivatedErrorMessage = "Claude 账号暂未激活，请联系管理员"
	claudeUnreachableErrorMessage  = "暂时无法连接账号激活校验服务，请检查网络或稍后重试"
)

type claudeActivationView struct {
	Status      string `json:"status"`
	Activated   bool   `json:"activated"`
	SSOEmail    string `json:"ssoEmail"`
	ClaudeEmail string `json:"claudeEmail,omitempty"`
	CheckedAt   string `json:"checkedAt"`
	Error       string `json:"error,omitempty"`
}

// Resolve and publish one generation at a time per verified subject. A slow
// response must never resurrect a grant superseded by a refresh.
type ssoActivationCache struct {
	subjects     sync.Map
	rpcTimeout   time.Duration
	cacheTTL     time.Duration
	pollInterval time.Duration
	lease        time.Duration
	failureLimit int
}

func newSSOActivationCache() *ssoActivationCache {
	return &ssoActivationCache{
		rpcTimeout:   bindingRPCTimeout,
		cacheTTL:     6 * time.Second,
		pollInterval: 5 * time.Second,
		lease:        20 * time.Second,
		failureLimit: 2,
	}
}

type bindingSlot struct {
	sync.Mutex
	current           *bindingEpoch
	expires, leaseEnd time.Time
	watchdog          *time.Timer
	failures          int
	view              claudeActivationView
}
type bindingEpoch struct {
	context.Context
	cancel            context.CancelFunc
	mailbox, revision string
	subject           string
	sessions          *ssoStore
	refresh           func(context.Context) bool
	mu                sync.RWMutex
	grant             string
}

// Caller holds the session lock. The mail stream is shared by live sessions
// for the same verified subject, and must stop at the last logout.
func (e *bindingEpoch) liveSessionLocked() bool {
	for _, session := range e.sessions.sessions {
		if session.binding == e && session.EmailVerified && sameMailbox(session.Email, e.subject) && session.lifetime.Err() == nil && e.sessions.clock().Before(session.Expires) {
			return true
		}
	}
	return false
}

func (e *bindingEpoch) revoke() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancel()
	e.grant = ""
}

func (slot *bindingSlot) revoke() {
	if slot.watchdog != nil {
		slot.watchdog.Stop()
		slot.watchdog = nil
	}
	slot.failures = 0
	slot.leaseEnd = time.Time{}
	if old := slot.current; old != nil {
		old.revoke()
		slot.current = nil
	}
	slot.expires = time.Time{}
}

// The slot lock is held across RPC and provisioning. Cancel streams
// independently of that lock, even if a resolver ignores its deadline.
// If Stop loses the race, never renew that generation.
func (slot *bindingSlot) renewLease(deadline time.Time) bool {
	if slot.watchdog != nil && !slot.watchdog.Stop() {
		return false
	}
	epoch := slot.current
	slot.failures = 0
	slot.leaseEnd = deadline
	slot.watchdog = time.AfterFunc(time.Until(deadline), func() {
		epoch.cancel()
		slot.Lock()
		defer slot.Unlock()
		if slot.current == epoch {
			slot.revoke()
		}
	})
	return true
}

func (s *Server) watchBinding(slot *bindingSlot, epoch *bindingEpoch, email string) {
	timer := time.NewTicker(s.ssoService().activations.pollInterval)
	defer timer.Stop()
	for {
		select {
		case <-epoch.Done():
			return
		case <-timer.C:
			slot.Lock()
			if slot.current != epoch || epoch.Err() != nil {
				slot.Unlock()
				return
			}
			epoch.sessions.mu.Lock()
			alive := epoch.liveSessionLocked()
			epoch.sessions.mu.Unlock()
			if !alive {
				slot.revoke()
				slot.Unlock()
				return
			}
			s.resolveLocked(epoch, slot, email, true, epoch)
			slot.Unlock()
		}
	}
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

func (s *Server) resolveLocked(ctx context.Context, slot *bindingSlot, email string, force bool, verified *bindingEpoch) claudeActivationView {
	policy := s.ssoService().activations
	now := time.Now()
	resolver := s.remoteBindingResolver()
	if slot.current != nil && (slot.current.Err() != nil || !now.Before(slot.leaseEnd)) {
		slot.revoke()
	}
	if validMailbox(email) && !force && resolver != nil && slot.current != nil && verified == slot.current && now.Before(slot.expires) {
		return slot.view
	}
	view := claudeActivationView{SSOEmail: email, CheckedAt: now.UTC().Format(time.RFC3339), Status: "unreachable", Error: claudeUnreachableErrorMessage}
	if resolver == nil || !validMailbox(email) {
		slot.revoke()
		return view
	}
	deadline := now.Add(policy.rpcTimeout)
	if slot.current != nil && slot.leaseEnd.Before(deadline) {
		deadline = slot.leaseEnd
	}
	call, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	res, err := resolver.ResolveBinding(call, email)
	now = time.Now()
	if slot.current != nil && (slot.current.Err() != nil || !now.Before(slot.leaseEnd)) {
		slot.revoke()
		return view
	}
	// Only a previously verified session of this generation can use grace.
	// Neither a new login nor a forced job/grant recheck gets stale authority.
	if slot.current != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errMailWatchUnavailable)) {
		slot.failures++
		if slot.failures >= policy.failureLimit {
			slot.revoke()
		} else if verified == slot.current {
			return slot.view
		}
		return view
	}
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		// A disconnected caller provides no evidence about other sessions.
		return view
	}
	if err != nil || call.Err() != nil || !sameMailbox(res.SSOEmail, email) || (res.Activated && (!validMailbox(res.ClaudeEmail) || res.Grant == "")) {
		slot.revoke()
		return view
	}
	view.Error = ""
	if !res.Activated {
		slot.revoke()
		view.Status = "unactivated"
		if res.Reason == "disabled" {
			view.Status = "disabled"
		}
		return view
	}
	view.Status = "active"
	view.Activated = true
	view.ClaudeEmail = strings.ToLower(strings.TrimSpace(res.ClaudeEmail))
	if slot.current != nil && (slot.current.Err() != nil || slot.current.mailbox != view.ClaudeEmail || slot.current.revision != res.Epoch) {
		slot.revoke()
	}
	if slot.current == nil {
		life, stop := context.WithCancel(s.lifetimeContext())
		epoch := &bindingEpoch{Context: life, cancel: stop, mailbox: view.ClaudeEmail, revision: res.Epoch,
			subject: email, sessions: s.ssoService().sessions}
		epoch.refresh = func(ctx context.Context) bool {
			slot.Lock()
			defer slot.Unlock()
			if slot.current != epoch || epoch.Err() != nil || ctx.Err() != nil {
				return false
			}
			refreshed := s.resolveLocked(ctx, slot, email, true, nil)
			return refreshed.Activated && slot.current == epoch && epoch.Err() == nil
		}
		slot.current = epoch
		go s.watchBinding(slot, epoch, email)
	}
	if !slot.renewLease(now.Add(policy.lease)) {
		slot.revoke()
		return claudeActivationView{SSOEmail: email, CheckedAt: view.CheckedAt, Status: "unreachable", Error: claudeUnreachableErrorMessage}
	}
	epoch := slot.current
	epoch.mu.Lock()
	epoch.grant = res.Grant
	epoch.mu.Unlock()
	view.CheckedAt = now.UTC().Format(time.RFC3339)
	slot.view = view
	slot.expires = now.Add(policy.cacheTTL)
	return view
}

// ensureBoundManagedAccount reuses an existing local managed Claude account
// mapped to claudeEmail (preserving login credentials and history), or creates
// a new managed account using the team environment policy on a fresh computer.
func (s *Server) ensureBoundManagedAccount(epoch *bindingEpoch, ssoEmail, claudeEmail string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(claudeEmail))
	sso := strings.ToLower(strings.TrimSpace(ssoEmail))
	if !validMailbox(email) {
		return "", errMailWatchRejected
	}

	s.claudeAccounts.mu.Lock()
	defer s.claudeAccounts.mu.Unlock()
	c := s.mailController()
	var mappedID string
	if c != nil {
		mappedID = c.findAccountIDForMailbox(email)
	}

	list, err := s.loadClaudeAccounts()
	if err != nil {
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
			if a.Source == "managed" && (sameMailbox(a.Email, email) || sameMailbox(a.BoundMailbox, email)) {
				accountID = a.ID
				break
			}
		}
	}
	if accountID == "" {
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
		})
		accountID = id
	}
	a := list.find(accountID)
	if a == nil || a.Status == "changed" || a.Status == "duplicate" || (a.Email != "" && !sameMailbox(a.Email, email)) || (a.BoundMailbox != "" && !sameMailbox(a.BoundMailbox, email)) {
		return "", errMailWatchRejected
	}
	changed := a.BoundMailbox == "" || a.Environment == nil || !a.Environment.RequireProxy
	if a.Environment == nil || (a.ProxyNodeID == "" && a.BoundMailbox == "") {
		env, node, err := s.initialAccountEnvironment(a.ProxyNodeID)
		if err != nil {
			return "", err
		}
		a.Environment, a.ProxyNodeID = env, node
	}
	a.Environment.RequireProxy = true
	if err := s.validateEmployeeEnvironment(a); err != nil {
		return "", err
	}
	a.BoundMailbox = email
	if !a.BrowserProfile {
		if _, err := list.ensureBrowserProfile(a.ID); err != nil {
			return "", err
		}
		changed = true
	}
	if changed {
		if err := s.saveClaudeAccounts(list); err != nil {
			return "", err
		}
	}
	if c != nil {
		c.bindDynamic(epoch, s.profile, accountID, email, sso)
	}
	return accountID, nil
}

// syncSessionWithActivation evaluates live mac-mini activation for session and
// updates the session's authorized accounts. When unactivated, disabled, or
// unreachable, session.Accounts is strictly cleared with zero local fallback.
func (s *Server) syncSessionWithActivation(ctx context.Context, token string, session ssoSession, force bool) (ssoSession, claudeActivationView) {
	service := s.ssoService()
	email := strings.ToLower(strings.TrimSpace(session.Email))
	entry, _ := service.activations.subjects.LoadOrStore(email, &bindingSlot{})
	slot := entry.(*bindingSlot)
	slot.Lock()
	defer slot.Unlock()
	if !session.EmailVerified || session.Subject == "" {
		email = ""
	}
	activation := s.resolveLocked(ctx, slot, email, force, session.binding)
	if !activation.Activated {
		session.binding = nil
		session.Accounts = map[string]string{}
		if ctx.Err() == nil {
			service.sessions.updateAccounts(token, session.Accounts, session.binding)
		}
		return session, activation
	}
	accountID, err := s.ensureBoundManagedAccount(slot.current, session.Email, activation.ClaudeEmail)
	if err != nil || slot.current.Err() != nil {
		slot.revoke()
		// Fail closed if the bound managed account cannot be prepared.
		session.binding = nil
		session.Accounts = map[string]string{}
		service.sessions.updateAccounts(token, session.Accounts, session.binding)
		activation.Activated = false
		activation.Status = "unreachable"
		activation.ClaudeEmail = ""
		activation.Error = claudeUnreachableErrorMessage
		return session, activation
	}
	session.binding = slot.current
	session.Accounts = map[string]string{accountID: activation.ClaudeEmail}
	service.sessions.updateAccounts(token, session.Accounts, session.binding)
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
