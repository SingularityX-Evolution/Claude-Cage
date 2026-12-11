package workbench

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	ssoSessionLifetime = 8 * time.Hour
	ssoPendingLifetime = 10 * time.Minute
	ssoCookieMaxAge    = int(ssoSessionLifetime / time.Second)
)

// ssoPending is the server-side half of an authorization request. The state
// value is single use; nonce and code verifier never leave the server.
type ssoPending struct {
	nonce      string
	verifier   string
	returnPath string
	expires    time.Time
}

// ssoSession is an authenticated employee. It is intentionally independent of
// the Cage local account: the local account decides whether the desktop is
// unlocked, the employee session decides which managed accounts and mailboxes
// the request may reach.
type ssoSession struct {
	Subject       string
	Email         string
	DisplayName   string
	Title         string
	Tag           string
	IsAdmin       bool
	EmailVerified bool
	Accounts      map[string]string
	Issued        time.Time
	Expires       time.Time
}

func (e ssoSession) authorized(accountID string) bool {
	if accountID == "" {
		return false
	}
	_, ok := e.Accounts[accountID]
	return ok
}

func (e ssoSession) mailbox(accountID string) string {
	return e.Accounts[accountID]
}

// ssoStore owns pending authorizations and employee sessions. Both are keyed by
// an unguessable random value; expired entries are swept whenever the store is
// used and never serialized to disk.
type ssoStore struct {
	mu       sync.Mutex
	now      func() time.Time
	pending  map[string]ssoPending
	sessions map[string]ssoSession
}

func newSSOStore() *ssoStore {
	return &ssoStore{now: time.Now, pending: map[string]ssoPending{}, sessions: map[string]ssoSession{}}
}

func (s *ssoStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// begin registers a fresh pending authorization and returns its state value.
func (s *ssoStore) begin(nonce, verifier, returnPath string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	for state, pending := range s.pending {
		if now.After(pending.expires) {
			delete(s.pending, state)
		}
	}
	state := randomToken()
	s.pending[state] = ssoPending{nonce: nonce, verifier: verifier, returnPath: returnPath, expires: now.Add(ssoPendingLifetime)}
	return state
}

// consume spends a pending authorization. It is removed whether or not it was
// still valid, so a replayed callback can never succeed twice.
func (s *ssoStore) consume(state string) (ssoPending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.pending[state]
	delete(s.pending, state)
	if !ok || !s.clock().Before(pending.expires) {
		return ssoPending{}, false
	}
	return pending, true
}

func (s *ssoStore) create(employee ssoSession) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	for token, session := range s.sessions {
		if !now.Before(session.Expires) {
			delete(s.sessions, token)
		}
	}
	token := randomToken()
	employee.Issued, employee.Expires = now, now.Add(ssoSessionLifetime)
	s.sessions[token] = employee
	return token
}

func (s *ssoStore) get(token string) (ssoSession, bool) {
	if token == "" {
		return ssoSession{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[token]
	if !ok {
		return ssoSession{}, false
	}
	if !s.clock().Before(session.Expires) {
		delete(s.sessions, token)
		return ssoSession{}, false
	}
	return session, true
}

func (s *ssoStore) delete(token string) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, token)
}

func (s *ssoStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// ssoCodeChallenge derives the S256 PKCE challenge from the verifier.
func ssoCodeChallenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func newSSOPKCEVerifier() string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// safeSSOReturnPath accepts only same-site absolute paths. Protocol-relative,
// absolute, backslash and control-character targets fall back to the workbench
// root so an authenticated redirect can never leave the app.
func safeSSOReturnPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "/"
	}
	if strings.ContainsAny(raw, "\\\r\n\t") {
		return "/"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Scheme != "" {
		return "/"
	}
	return raw
}

func (s *Server) ssoCookieName() string      { return s.cookieName() + "-sso" }
func (s *Server) ssoStateCookieName() string { return s.cookieName() + "-sso-state" }

func (s *Server) setSSOCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.ssoCookieName(),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   ssoCookieMaxAge,
	})
}

func (s *Server) clearSSOCookies(w http.ResponseWriter) {
	for _, name := range []string{s.ssoCookieName(), s.ssoStateCookieName()} {
		http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	}
}

// sessionFromRequest returns the employee session bound to the SSO cookie.
func (s *Server) sessionFromRequest(r *http.Request) (ssoSession, bool) {
	service := s.ssoService()
	if service == nil || !service.config.enabled {
		return ssoSession{}, false
	}
	cookie, err := r.Cookie(s.ssoCookieName())
	if err != nil {
		return ssoSession{}, false
	}
	return service.sessions.get(cookie.Value)
}
