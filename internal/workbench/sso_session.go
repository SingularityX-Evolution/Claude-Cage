package workbench

import (
	"context"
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
	ssoMaxPending      = 256
	ssoMaxSessions     = 1024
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
	binding       *bindingEpoch
	lifetime      context.Context
	cancel        context.CancelFunc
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
	pendingMu   sync.Mutex
	startWindow time.Time
	starts      int
	lifetime    time.Duration
	mu          sync.Mutex
	now         func() time.Time
	pending     map[string]ssoPending
	sessions    map[string]ssoSession
}

func newSSOStore() *ssoStore {
	return &ssoStore{now: time.Now, lifetime: ssoSessionLifetime, pending: map[string]ssoPending{}, sessions: map[string]ssoSession{}}
}

func (s *ssoStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// begin registers a fresh pending authorization and returns its state value.
func (s *ssoStore) begin(nonce, verifier, returnPath string) string {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	now := s.clock()
	if !now.Before(s.startWindow.Add(time.Minute)) {
		s.startWindow = now
		s.starts = 0
	}
	if s.starts >= ssoMaxPending {
		return ""
	}
	for state, pending := range s.pending {
		if !now.Before(pending.expires) {
			delete(s.pending, state)
		}
	}
	if len(s.pending) >= ssoMaxPending {
		return ""
	}
	s.starts++
	state := randomToken()
	s.pending[state] = ssoPending{nonce: nonce, verifier: verifier, returnPath: returnPath, expires: now.Add(ssoPendingLifetime)}
	return state
}

// consume spends a pending authorization. It is removed whether or not it was
// still valid, so a replayed callback can never succeed twice.
func (s *ssoStore) consume(state string) (ssoPending, bool) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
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
			s.removeLocked(token)
		}
	}
	if len(s.sessions) >= ssoMaxSessions {
		return ""
	}
	token := randomToken()
	employee.lifetime, employee.cancel = context.WithTimeout(context.Background(), s.lifetime)
	employee.Issued, employee.Expires = now, now.Add(s.lifetime)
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
	if session.lifetime.Err() != nil || !s.clock().Before(session.Expires) {
		s.removeLocked(token)
		return ssoSession{}, false
	}
	return session, true
}

func (s *ssoStore) updateAccounts(token string, accounts map[string]string, binding *bindingEpoch) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[token]
	if !ok {
		return
	}
	cloned := make(map[string]string, len(accounts))
	for k, v := range accounts {
		cloned[k] = v
	}
	session.Accounts = cloned
	session.binding = binding
	s.sessions[token] = session
}

func (s *ssoStore) delete(token string) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(token)
}

func (s *ssoStore) removeLocked(token string) {
	if session, ok := s.sessions[token]; ok {
		session.cancel()
		delete(s.sessions, token)
	}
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

func (s *Server) secureSSOCookie(r *http.Request) bool {
	redirect := s.ssoService().config.redirectURL
	return r.TLS != nil || strings.HasPrefix(s.origin, "https://") || (redirect != nil && redirect.Scheme == "https")
}

func (s *Server) setSSOCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: s.ssoCookieName(), Secure: s.secureSSOCookie(r),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   ssoCookieMaxAge,
	})
}

func (s *Server) clearSSOCookies(w http.ResponseWriter, r *http.Request) {
	for _, name := range []string{s.ssoCookieName(), s.ssoStateCookieName()} {
		http.SetCookie(w, &http.Cookie{Name: name, Secure: s.secureSSOCookie(r), Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	}
}
