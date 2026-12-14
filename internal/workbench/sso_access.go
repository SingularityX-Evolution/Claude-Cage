package workbench

import (
	"context"
	"net/http"
	"path"
	"strings"
)

type ssoEmployeeKey struct{}

// Keep the admitted identity on the request. Expiration cancels that request,
// including hijacked WebSockets, and never converts it into a local operator.
func scopedEmployee(ctx context.Context) (ssoSession, bool) {
	employee, ok := ctx.Value(ssoEmployeeKey{}).(ssoSession)
	return employee, ok
}

func publicSSORequest(r *http.Request) bool {
	if r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path || r.Header.Get("Upgrade") != "" {
		return false
	}
	if r.Method == http.MethodPost {
		return r.URL.Path == "/api/sso/logout"
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		return false
	}
	switch r.URL.Path {
	case "/", "/index.html", "/cage.png", "/favicon.ico", "/api/sso/login", "/api/sso/callback", "/api/sso/status":
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/assets/")
}

func employeeDenied(w http.ResponseWriter) {
	http.Error(w, "无权访问此工作台资源", http.StatusForbidden)
}

func (e ssoSession) ownsDesktop(list *claudeAccountList, id string) bool {
	if !validClaudeID(id) || list.DesktopRedirects[id] != "" || id == list.PendingDesktop {
		return false
	}
	owner := list.desktopOwner(id)
	return owner != nil && owner.Source == "managed" && e.authorized(owner.ID)
}

// Only the fixed login command has an account-bound PTY. Interactive Claude
// terminals return to an unrestricted VM shell, even with a selected account.
func (e ssoSession) ownsTerminal(row map[string]any) bool {
	id, _ := row["claude_account_id"].(string)
	return row["host_input"] != true && row["cli_session_id"] == "" && row["kind"] == "claude-login" && row["claude_account_source"] == "managed" && e.authorized(id)
}

func (e ssoSession) accountList(list claudeAccountList) claudeAccountList {
	visible := make([]claudeAccount, 0, len(e.Accounts))
	for _, a := range list.Accounts {
		if a.Source == "managed" && e.authorized(a.ID) {
			visible = append(visible, a)
		}
	}
	list.Accounts = visible
	if !e.authorized(list.PendingLogin) {
		list.PendingLogin = ""
	}
	return list
}

// Check the path before validation, readiness checks or WebSocket upgrade.
// Mutations also check the binding on the registry snapshot they will change.
func (s *Server) ssoDesktop(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if e, scoped := scopedEmployee(r.Context()); scoped {
			s.claudeAccounts.mu.Lock()
			list, err := s.loadClaudeAccounts()
			s.claudeAccounts.mu.Unlock()
			if err != nil {
				requestError(w, err)
				return
			}
			if !e.ownsDesktop(&list, r.PathValue("id")) {
				employeeDenied(w)
				return
			}
		}
		next(w, r)
	}
}

func allowTerminal(w http.ResponseWriter, r *http.Request, t *terminalSession) bool {
	e, scoped := scopedEmployee(r.Context())
	if scoped && (t == nil || !e.ownsTerminal(t.summary())) {
		employeeDenied(w)
		return false
	}
	return true
}

// Called with the registry locked after a forced same-epoch resolution.
// Recheck this exact session, not merely another session of the subject.
// Release both locks before guest I/O so revocation can interrupt it.
func (e ssoSession) desktopAuthorized(list *claudeAccountList, id string) bool {
	b := e.binding
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.Err() != nil || b.grant == "" || !sameMailbox(b.subject, e.Email) || !e.ownsDesktop(list, id) {
		return false
	}
	a := list.desktopOwner(id)
	if !sameMailbox(a.BoundMailbox, b.mailbox) || !sameMailbox(e.mailbox(a.ID), b.mailbox) {
		return false
	}
	b.sessions.mu.Lock()
	defer b.sessions.mu.Unlock()
	for _, live := range b.sessions.sessions {
		if live.lifetime == e.lifetime && live.Subject == e.Subject && live.EmailVerified && sameMailbox(live.Email, b.subject) &&
			live.lifetime.Err() == nil && b.sessions.clock().Before(live.Expires) && sameMailbox(live.mailbox(a.ID), b.mailbox) {
			return true
		}
	}
	return false
}
