package workbench

import (
	"net/http"
	"os"
	"strings"
)

// ssoService groups the server-only SSO state. It is created lazily from the
// environment, so a workbench without SSO keeps exactly its previous behavior
// and never performs network calls to an identity provider.
type ssoService struct {
	config      ssoConfig
	configErr   string
	oidc        *ssoOIDC
	identities  *ssoIdentityStore
	identityErr string
	sessions    *ssoStore
}

func newSSOService(profile string, lookup func(string) (string, bool)) *ssoService {
	service := &ssoService{sessions: newSSOStore()}
	config, err := loadSSOConfig(lookup)
	service.config = config
	if err != nil {
		service.configErr = err.Error()
		return service
	}
	if !config.enabled {
		return service
	}
	service.oidc = newSSOOIDC(config)
	identities, err := loadSSOIdentityStore(profile)
	if err != nil {
		service.identityErr = err.Error()
		return service
	}
	service.identities = identities
	return service
}

func (s *Server) lookupEnv(key string) (string, bool) {
	if s.envLookup != nil {
		return s.envLookup(key)
	}
	return os.LookupEnv(key)
}

// ssoService returns the lazily created server-side SSO state. The returned
// pointer is immutable apart from its internal caches and locked stores.
func (s *Server) ssoService() *ssoService {
	if s == nil {
		return nil
	}
	s.ssoMu.Lock()
	defer s.ssoMu.Unlock()
	if s.ssoCtl == nil {
		s.ssoCtl = newSSOService(s.profile, s.lookupEnv)
	}
	return s.ssoCtl
}

// ssoReady reports whether SSO is enabled with a complete, valid configuration.
func (s *Server) ssoReady() bool {
	service := s.ssoService()
	return service != nil && service.config.enabled && service.configErr == "" && service.identityErr == "" && service.oidc != nil
}

// ssoEmployeeSession returns the authenticated employee for r, if any.
func (s *Server) ssoEmployeeSession(r *http.Request) (ssoSession, bool) {
	service := s.ssoService()
	if service == nil || !service.config.enabled || service.configErr != "" {
		return ssoSession{}, false
	}
	cookie, err := r.Cookie(s.ssoCookieName())
	if err != nil {
		return ssoSession{}, false
	}
	return service.sessions.get(cookie.Value)
}

// ssoProtect wraps a protected workbench API. Without SSO it is a no-op, which
// keeps every existing local-workbench test and deployment backward compatible.
func (s *Server) ssoProtect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		service := s.ssoService()
		if service == nil || !service.config.enabled {
			next(w, r)
			return
		}
		if service.configErr != "" || service.identityErr != "" {
			http.Error(w, "单点登录尚未正确配置，请联系管理员", http.StatusServiceUnavailable)
			return
		}
		if _, ok := s.ssoEmployeeSession(r); !ok {
			http.Error(w, "请先使用飞书登录", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// ssoScopedAccount protects an account-scoped mail route: an unauthenticated
// request is 401 and a cross-employee account ID is 403.
func (s *Server) ssoScopedAccount(next http.HandlerFunc) http.HandlerFunc {
	return s.ssoProtect(func(w http.ResponseWriter, r *http.Request) {
		service := s.ssoService()
		if service == nil || !service.config.enabled {
			next(w, r)
			return
		}
		session, ok := s.ssoEmployeeSession(r)
		if !ok {
			http.Error(w, "请先使用飞书登录", http.StatusUnauthorized)
			return
		}
		accountID := r.PathValue("id")
		if accountID != "" && !session.authorized(accountID) {
			http.Error(w, "无权访问该账号", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

// ssoAuthorizeAccount writes the appropriate 401/403 response and returns
// false when the current employee may not touch accountID. Without SSO it
// always allows the request.
func (s *Server) ssoAuthorizeAccount(w http.ResponseWriter, r *http.Request, accountID string) bool {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		return true
	}
	session, ok := s.ssoEmployeeSession(r)
	if !ok {
		http.Error(w, "请先使用飞书登录", http.StatusUnauthorized)
		return false
	}
	if !session.authorized(accountID) {
		http.Error(w, "无权访问该账号", http.StatusForbidden)
		return false
	}
	return true
}

// ssoVisibleAccount reports whether an account may be listed for this request.
func (s *Server) ssoVisibleAccount(r *http.Request, accountID string) bool {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		return true
	}
	session, ok := s.ssoEmployeeSession(r)
	if !ok {
		return false
	}
	return session.authorized(accountID)
}

// filterClaudePanelForEmployee removes managed accounts outside the signed-in
// employee's mapping. The detected default account is hidden too when it is
// not one of the employee's own accounts.
func (s *Server) filterClaudePanelForEmployee(r *http.Request, view *claudePanel) {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		return
	}
	session, ok := s.ssoEmployeeSession(r)
	if !ok {
		view.Accounts = nil
		view.Detected = nil
		return
	}
	visible := make([]claudePanelAccount, 0, len(view.Accounts))
	for _, account := range view.Accounts {
		if session.authorized(account.ID) {
			visible = append(visible, account)
		}
	}
	view.Accounts = visible
	// Login notices are administrator context for the default terminal and are
	// not employee-scoped, so they are withheld under SSO.
	view.LoginNotice = ""
	if view.Detected != nil {
		allowed := false
		for _, account := range visible {
			if account.Email != "" && strings.EqualFold(account.Email, view.Detected.Email) {
				allowed = true
				break
			}
		}
		if !allowed {
			view.Detected = nil
		}
	}
}

// ssoAllowAccountMutation enforces that an authenticated employee can only
// change accounts assigned to them. Global scheduling and default-account
// changes stay with administrators; without SSO the check allows everything.
func (s *Server) ssoAllowAccountMutation(w http.ResponseWriter, r *http.Request, input claudeAccountInput) bool {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		return true
	}
	session, ok := s.ssoEmployeeSession(r)
	if !ok {
		http.Error(w, "请先使用飞书登录", http.StatusUnauthorized)
		return false
	}
	if input.ID != "" && !session.authorized(input.ID) {
		http.Error(w, "无权操作该账号", http.StatusForbidden)
		return false
	}
	for _, id := range input.Order {
		if id != "" && !session.authorized(id) {
			http.Error(w, "无权调整账号顺序", http.StatusForbidden)
			return false
		}
	}
	switch input.Action {
	case "scheduling", "refresh_default", "join":
		if !session.IsAdmin {
			http.Error(w, "该操作需要管理员权限", http.StatusForbidden)
			return false
		}
	}
	return true
}
