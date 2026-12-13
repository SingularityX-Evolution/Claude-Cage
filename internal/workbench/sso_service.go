package workbench

import (
	"net/http"
	"os"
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
	activations *ssoActivationCache
}

func (s *Server) newSSOService() *ssoService {
	service := &ssoService{sessions: newSSOStore(), activations: newSSOActivationCache()}
	config, err := loadSSOConfig(s.lookupEnv)
	service.config = config
	if err != nil {
		service.configErr = err.Error()
		return service
	}
	if !config.enabled {
		return service
	}
	service.oidc = newSSOOIDC(config)
	mapping, err := s.mailIdentitySnapshot()
	if err != nil {
		if s.remoteBindingActive() {
			service.identities = newSSOIdentityStore(nil)
			return service
		}
		service.identityErr = err.Error()
		return service
	}
	service.identities = newSSOIdentityStore(mapping.Employees)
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
		s.ssoCtl = s.newSSOService()
	}
	return s.ssoCtl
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

func (s *Server) ssoAlias(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.ssoService().config.enabled {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	}
}

// Mail remains scoped to the employee's assignment even for an operator.
func ssoMailAccount(r *http.Request, id string) bool {
	employee, authenticated := r.Context().Value(ssoEmployeeKey{}).(ssoSession)
	return !authenticated || employee.authorized(id)
}

func ssoScopedAccount(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !ssoMailAccount(r, r.PathValue("id")) {
			employeeDenied(w)
			return
		}
		next(w, r)
	}
}

// filterClaudePanelForEmployee removes managed accounts outside the signed-in
// employee's mapping. The detected default account is hidden too when it is
// not one of the employee's own accounts.
func (s *Server) filterClaudePanelForEmployee(r *http.Request, view *claudePanel) {
	session, scoped := scopedEmployee(r.Context())
	if !scoped {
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
			identity := claudeIdentityHash(account.Email, account.Organization)
			if account.Email != "" && account.Source == "managed" && identity == view.Detected.Identity &&
				identity == claudeIdentityHash(view.Detected.Email, view.Detected.Organization) {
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
	session, scoped := scopedEmployee(r.Context())
	if !scoped {
		return true
	}
	if input.Environment != nil || input.ProxyNodeID != nil || input.DesktopDedicatedNetwork != nil {
		employeeDenied(w)
		return false
	}
	switch input.Action {
	case "usage_panel":
		return true
	case "refresh":
		if session.authorized(input.ID) {
			return true
		}
	}
	employeeDenied(w)
	return false
}
