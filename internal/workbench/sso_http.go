package workbench

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ssoCallbackTimeout bounds the token exchange and userinfo calls. The whole
// callback stays well inside the browser's own navigation timeout.
const ssoCallbackTimeout = 15 * time.Second

type ssoEmployeeAccountView struct {
	AccountID string `json:"account_id"`
	Mailbox   string `json:"mailbox"`
}

type ssoEmployeeView struct {
	Subject       string                   `json:"subject,omitempty"`
	Email         string                   `json:"email"`
	DisplayName   string                   `json:"display_name,omitempty"`
	Title         string                   `json:"title,omitempty"`
	Tag           string                   `json:"tag,omitempty"`
	IsAdmin       bool                     `json:"is_admin"`
	EmailVerified bool                     `json:"email_verified"`
	Accounts      []ssoEmployeeAccountView `json:"accounts"`
	ExpiresAt     int64                    `json:"expires_at"`
}

type ssoStatusView struct {
	Enabled       bool             `json:"enabled"`
	Authenticated bool             `json:"authenticated"`
	ConfigError   string           `json:"config_error,omitempty"`
	Employee      *ssoEmployeeView `json:"employee,omitempty"`
}

// isSSOBootstrapPath lists the routes the browser must reach while it is not
// yet authenticated: the login entry, the IdP redirect callback and the status
// probe used to render the login page. They perform their own state checks.
func isSSOBootstrapPath(path string) bool {
	switch path {
	case "/api/sso/status", "/api/sso/login", "/api/sso/callback", "/api/sso/logout":
		return true
	default:
		return false
	}
}

func (s *Server) ssoStatus(w http.ResponseWriter, r *http.Request) {
	service := s.ssoService()
	view := ssoStatusView{}
	if service == nil || !service.config.enabled {
		jsonReply(w, view)
		return
	}
	view.Enabled = true
	if service.configErr != "" {
		view.ConfigError = service.configErr
		jsonReply(w, view)
		return
	}
	if service.identityErr != "" {
		view.ConfigError = service.identityErr
		jsonReply(w, view)
		return
	}
	session, ok := s.ssoEmployeeSession(r)
	if !ok {
		jsonReply(w, view)
		return
	}
	view.Authenticated = true
	view.Employee = &ssoEmployeeView{
		Subject:       session.Subject,
		Email:         session.Email,
		DisplayName:   session.DisplayName,
		Title:         session.Title,
		Tag:           session.Tag,
		IsAdmin:       session.IsAdmin,
		EmailVerified: session.EmailVerified,
		Accounts:      []ssoEmployeeAccountView{},
		ExpiresAt:     session.Expires.Unix(),
	}
	for accountID, mailbox := range session.Accounts {
		view.Employee.Accounts = append(view.Employee.Accounts, ssoEmployeeAccountView{AccountID: accountID, Mailbox: mailbox})
	}
	jsonReply(w, view)
}

func (s *Server) ssoLogin(w http.ResponseWriter, r *http.Request) {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		http.NotFound(w, r)
		return
	}
	returnPath := safeSSOReturnPath(r.URL.Query().Get("return"))
	if service.configErr != "" {
		s.redirectSSOError(w, r, returnPath, "config")
		return
	}
	if service.identityErr != "" {
		s.redirectSSOError(w, r, returnPath, "config")
		return
	}
	if _, ok := s.ssoEmployeeSession(r); ok {
		http.Redirect(w, r, returnPath, http.StatusFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ssoHTTPTimeout)
	defer cancel()
	nonce := randomToken()
	verifier := newSSOPKCEVerifier()
	state := service.sessions.begin(nonce, verifier, returnPath)
	authorizeURL, err := service.oidc.authorizeURL(ctx, state, nonce, verifier, service.config.redirectURL.String())
	if err != nil {
		s.redirectSSOError(w, r, returnPath, "provider")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.ssoStateCookieName(),
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ssoPendingLifetime / time.Second),
	})
	http.Redirect(w, r, authorizeURL, http.StatusFound)
}

func (s *Server) ssoCallback(w http.ResponseWriter, r *http.Request) {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		http.NotFound(w, r)
		return
	}
	query := r.URL.Query()
	state := query.Get("state")
	// Bind the callback to the browser that started the flow, then spend the
	// server-side pending record. Replayed or mismatched state is rejected.
	if state == "" {
		s.redirectSSOError(w, r, "/", "state")
		return
	}
	cookie, err := r.Cookie(s.ssoStateCookieName())
	if err != nil || !equalSecret(cookie.Value, state) {
		s.redirectSSOError(w, r, "/", "state")
		return
	}
	pending, ok := service.sessions.consume(state)
	if !ok {
		s.redirectSSOError(w, r, "/", "state")
		return
	}
	s.clearSSOCookies(w)
	if query.Get("error") != "" {
		s.redirectSSOError(w, r, pending.returnPath, "denied")
		return
	}
	if service.configErr != "" || service.identityErr != "" {
		s.redirectSSOError(w, r, pending.returnPath, "config")
		return
	}
	code := query.Get("code")
	if code == "" {
		s.redirectSSOError(w, r, pending.returnPath, "denied")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ssoCallbackTimeout)
	defer cancel()
	tokens, err := service.oidc.exchangeCode(ctx, code, pending.verifier, service.config.redirectURL.String())
	if err != nil {
		s.redirectSSOError(w, r, pending.returnPath, "provider")
		return
	}
	claims, err := service.oidc.verifyIDToken(ctx, tokens.IDToken, pending.nonce)
	if err != nil {
		s.redirectSSOError(w, r, pending.returnPath, "provider")
		return
	}
	userinfo, err := service.oidc.userinfo(ctx, tokens.AccessToken)
	if err != nil {
		// A provider that advertises userinfo but cannot answer must not be
		// trusted to have omitted isForbidden or an employee identity.
		s.redirectSSOError(w, r, pending.returnPath, "provider")
		return
	}
	if subject := claimsString(userinfo, "sub"); subject != "" && subject != claimsString(claims, "sub") {
		s.redirectSSOError(w, r, pending.returnPath, "provider")
		return
	}
	merged := mergeSSOClaims(claims, userinfo)
	subject := claimsString(merged, "sub")
	rawEmail := strings.TrimSpace(toSSOString(merged["email"]))
	if rawEmail == "" {
		rawEmail = claimsEmail(merged)
	}
	email := canonicalEmployeeEmail(rawEmail)
	if subject == "" {
		s.redirectSSOError(w, r, pending.returnPath, "provider")
		return
	}
	if claimsBool(merged, "isForbidden", "IsForbidden", "is_forbidden") {
		s.redirectSSOError(w, r, pending.returnPath, "forbidden")
		return
	}
	if rawEmail != "" && email == "" {
		// A malformed address cannot be checked against the allow-list.
		s.redirectSSOError(w, r, pending.returnPath, "domain")
		return
	}
	if email != "" && !service.config.emailAllowedDomain(email) {
		s.redirectSSOError(w, r, pending.returnPath, "domain")
		return
	}
	employee, ok := service.identities.find(subject, email)
	if !ok {
		s.redirectSSOError(w, r, pending.returnPath, "unassigned")
		return
	}
	accounts := employee.authorizedAccounts()
	if len(accounts) == 0 {
		s.redirectSSOError(w, r, pending.returnPath, "unassigned")
		return
	}
	session := ssoSession{
		Subject:       subject,
		Email:         firstNonEmpty(email, canonicalEmployeeEmail(employee.Email)),
		DisplayName:   firstNonEmpty(employee.DisplayName, claimsString(merged, "displayName", "DisplayName", "name", "Name")),
		Title:         claimsString(merged, "title", "Title"),
		Tag:           claimsString(merged, "tag", "Tag"),
		IsAdmin:       employee.IsAdmin || claimsBool(merged, "isAdmin", "IsAdmin"),
		EmailVerified: claimsBool(merged, "email_verified", "EmailVerified", "emailVerified"),
		Accounts:      accounts,
	}
	token := service.sessions.create(session)
	s.setSSOCookie(w, token)
	http.Redirect(w, r, pending.returnPath, http.StatusFound)
}

func (s *Server) ssoLogout(w http.ResponseWriter, r *http.Request) {
	service := s.ssoService()
	if service != nil {
		if cookie, err := r.Cookie(s.ssoCookieName()); err == nil {
			service.sessions.delete(cookie.Value)
		}
	}
	s.clearSSOCookies(w)
	reply := map[string]any{"ok": true}
	if service != nil && service.config.enabled && service.oidc != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		if discovery, err := service.oidc.metadata(ctx); err == nil && discovery.EndSessionEndpoint != "" {
			if parsed, err := url.Parse(discovery.EndSessionEndpoint); err == nil && safeSSOEndpoint(parsed) {
				reply["logout_url"] = parsed.String()
			}
		}
		cancel()
	}
	jsonReply(w, reply)
}

func (s *Server) redirectSSOError(w http.ResponseWriter, r *http.Request, returnPath, code string) {
	target := safeSSOReturnPath(returnPath)
	parsed, err := url.Parse(target)
	if err != nil {
		parsed = &url.URL{Path: "/"}
	}
	query := parsed.Query()
	query.Set("sso_error", code)
	parsed.RawQuery = query.Encode()
	http.Redirect(w, r, parsed.String(), http.StatusFound)
}

// mergeSSOClaims overlays userinfo onto ID token claims. The ID token remains
// authoritative for the subject; userinfo may fill in a display email and the
// Casdoor-specific isForbidden flag.
func mergeSSOClaims(claims, userinfo map[string]any) map[string]any {
	merged := make(map[string]any, len(claims)+len(userinfo))
	for key, value := range claims {
		merged[key] = value
	}
	for key, value := range userinfo {
		if key == "sub" {
			continue
		}
		if _, exists := merged[key]; !exists || strings.TrimSpace(toSSOString(merged[key])) == "" {
			merged[key] = value
		}
	}
	if claimsBool(claims, "isForbidden", "IsForbidden", "is_forbidden") ||
		claimsBool(userinfo, "isForbidden", "IsForbidden", "is_forbidden") {
		merged["isForbidden"] = true
	}
	return merged
}

func toSSOString(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
