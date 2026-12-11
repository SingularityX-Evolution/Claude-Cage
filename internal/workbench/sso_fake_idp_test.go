package workbench

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// fakeSSOIdP is a self-contained OIDC provider for integration tests. It serves
// real discovery metadata, a real RSA JWKS and RS256-signed ID tokens, and it
// validates the PKCE code verifier and authorization code single use just like
// Casdoor. No real credential or employee identity appears here.
type fakeSSOIdP struct {
	t            *testing.T
	server       *httptest.Server
	key          *rsa.PrivateKey
	signKey      *rsa.PrivateKey
	kid          string
	clientID     string
	clientSecret string
	redirect     string

	mu       sync.Mutex
	codes    map[string]fakeSSOCode
	lastAuth url.Values

	userinfo map[string]any
	// mutate runs after the standard claims are assembled, so a test can
	// change the nonce, issuer, audience or expiry before signing.
	mutate func(map[string]any)
	// dropUserinfoSub simulates a provider whose userinfo omits `sub`.
	dropUserinfoSub bool
	tokenStatus     int
}

type fakeSSOCode struct {
	nonce       string
	challenge   string
	redirectURI string
	clientID    string
	used        bool
}

func newFakeSSOIdP(t *testing.T, clientID, redirect string) *fakeSSOIdP {
	t.Helper()
	key := mustRSAKey(t)
	idp := &fakeSSOIdP{
		t:        t,
		key:      key,
		signKey:  key,
		kid:      "cage-test-key-1",
		clientID: clientID,
		redirect: redirect,
		codes:    map[string]fakeSSOCode{},
		userinfo: map[string]any{
			"sub":         "subject-alice",
			"email":       "alice@singularity-x.ai",
			"displayName": "Alice Chen",
			"title":       "Engineer",
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", idp.discovery)
	mux.HandleFunc("GET /.well-known/jwks", idp.jwks)
	mux.HandleFunc("GET /login/oauth/authorize", idp.authorize)
	mux.HandleFunc("POST /api/login/oauth/access_token", idp.token)
	mux.HandleFunc("GET /api/userinfo", idp.userinfoHandler)
	mux.HandleFunc("GET /api/logout", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

func mustRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func (f *fakeSSOIdP) url() string { return f.server.URL }

func (f *fakeSSOIdP) discovery(w http.ResponseWriter, r *http.Request) {
	writeFakeJSON(w, map[string]any{
		"issuer":                           f.url(),
		"authorization_endpoint":           f.url() + "/login/oauth/authorize",
		"token_endpoint":                   f.url() + "/api/login/oauth/access_token",
		"userinfo_endpoint":                f.url() + "/api/userinfo",
		"jwks_uri":                         f.url() + "/.well-known/jwks",
		"end_session_endpoint":             f.url() + "/api/logout",
		"code_challenge_methods_supported": []string{"S256"},
		"scopes_supported":                 []string{"openid", "email", "profile"},
	})
}

func (f *fakeSSOIdP) jwks(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	key, kid := f.key, f.kid
	f.mu.Unlock()
	writeFakeJSON(w, map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(bigEndianExponent(key.E)),
	}}})
}

func bigEndianExponent(exponent int) []byte {
	var out []byte
	for exponent > 0 {
		out = append([]byte{byte(exponent & 0xff)}, out...)
		exponent >>= 8
	}
	return out
}

func (f *fakeSSOIdP) authorize(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	f.mu.Lock()
	f.lastAuth = query
	f.mu.Unlock()
	if query.Get("response_type") != "code" || query.Get("code_challenge_method") != "S256" ||
		query.Get("code_challenge") == "" || query.Get("state") == "" || query.Get("nonce") == "" ||
		query.Get("client_id") != f.clientID || query.Get("redirect_uri") != f.redirect {
		http.Error(w, "invalid authorization request", http.StatusBadRequest)
		return
	}
	code := "code-" + randomToken()[:16]
	f.mu.Lock()
	f.codes[code] = fakeSSOCode{
		nonce:       query.Get("nonce"),
		challenge:   query.Get("code_challenge"),
		redirectURI: query.Get("redirect_uri"),
		clientID:    query.Get("client_id"),
	}
	f.mu.Unlock()
	target, _ := url.Parse(f.redirect)
	q := target.Query()
	q.Set("code", code)
	q.Set("state", query.Get("state"))
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (f *fakeSSOIdP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if f.tokenStatus != 0 {
		http.Error(w, "token endpoint unavailable", f.tokenStatus)
		return
	}
	code := r.Form.Get("code")
	f.mu.Lock()
	entry, ok := f.codes[code]
	delete(f.codes, code)
	f.mu.Unlock()
	f.mu.Lock()
	requiredSecret := f.clientSecret
	f.mu.Unlock()
	if !ok || entry.used || r.Form.Get("grant_type") != "authorization_code" ||
		r.Form.Get("client_id") != entry.clientID || r.Form.Get("redirect_uri") != entry.redirectURI ||
		(requiredSecret != "" && r.Form.Get("client_secret") != requiredSecret) {
		http.Error(w, "invalid_grant", http.StatusBadRequest)
		return
	}
	if ssoCodeChallenge(r.Form.Get("code_verifier")) != entry.challenge {
		http.Error(w, "invalid pkce verifier", http.StatusBadRequest)
		return
	}
	now := time.Now()
	claims := map[string]any{
		"iss": f.url(), "aud": f.clientID, "sub": "subject-alice",
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"nonce": entry.nonce, "email_verified": true,
		"email": "alice@singularity-x.ai", "displayName": "Alice Chen",
		"title": "Engineer", "signupApplication": "cage",
	}
	if f.mutate != nil {
		f.mutate(claims)
	}
	f.mu.Lock()
	signKey := f.signKey
	kid := f.kid
	f.mu.Unlock()
	writeFakeJSON(w, map[string]any{
		"access_token": "fake-access-token",
		"token_type":   "Bearer",
		"expires_in":   300,
		"id_token":     signFakeJWT(f.t, signKey, kid, claims),
	})
}

func (f *fakeSSOIdP) userinfoHandler(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer fake-access-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	claims := map[string]any{}
	for key, value := range f.userinfo {
		claims[key] = value
	}
	dropSub := f.dropUserinfoSub
	f.mu.Unlock()
	if dropSub {
		delete(claims, "sub")
	}
	writeFakeJSON(w, claims)
}

// setUserinfo replaces the userinfo claims used by the next login.
func (f *fakeSSOIdP) setUserinfo(claims map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userinfo = claims
}

// rotateKey publishes a new RSA key under a new kid. The next login must refresh
// the cached JWKS instead of rejecting the token.
func (f *fakeSSOIdP) rotateKey() {
	key := mustRSAKey(f.t)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.key, f.signKey, f.kid = key, key, "cage-test-key-2"
}

func (f *fakeSSOIdP) breakSignature() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signKey = mustRSAKey(f.t)
}

func signFakeJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func writeFakeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
