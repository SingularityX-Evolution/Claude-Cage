package workbench

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSSOSubjectAndVerifiedEmail(t *testing.T) {
	h := newSSOHarness(t)
	// Use one pinned employee and one email-only employee in the same snapshot.
	mapping := mailIdentityFile{Version: 2, Employees: []ssoEmployeeIdentity{
		{Sub: " pinned ", Role: "employee", Email: "pinned@example.test", Accounts: []ssoEmployeeAccount{{ssoTestAccountA, "one@example.test"}}},
		{Email: "fallback@example.test", Accounts: []ssoEmployeeAccount{{ssoTestAccountB, "two@example.test"}}},
	}}
	if err := writePrivate(h.identity, mapping); err != nil {
		t.Fatal(err)
	}
	delete(h.env, ssoAllowedDomainsEnv)
	for _, tc := range []struct {
		name, sub, email string
		verification     any
		want             int
	}{
		{"exact", " pinned ", "", nil, 302}, {"different bytes", "pinned", "pinned@example.test", true, 403},
		{"pinned email", "other", "pinned@example.test", true, 403}, {"verified", "other", "Fallback@Example.Test", true, 302},
		{"false", "other", "fallback@example.test", false, 403}, {"missing", "other", "fallback@example.test", nil, 403}, {"string true", "other", "fallback@example.test", "true", 302}, {"unrecognized string", "other", "fallback@example.test", "yes", 403},
		{"username", "other", "", true, 403}, {"display", "other", "A <fallback@example.test>", true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.idp.mutate = func(c map[string]any) {
				c["sub"] = tc.sub
				c["email"] = tc.email
				c["preferred_username"] = "fallback@example.test"
				delete(c, "email_verified")
				if tc.verification != nil {
					c["email_verified"] = tc.verification
				}
			}
			h.idp.setUserinfo(map[string]any{"sub": tc.sub, "email_verified": true})
			before := h.server.ssoService().sessions.count()
			_, res, err := h.callbackLocation()
			if err != nil {
				t.Fatal(err)
			}
			success := h.server.ssoService().sessions.count() > before
			if res.StatusCode != tc.want || success != (tc.want == 302) {
				t.Errorf("status %d, session issued %t", res.StatusCode, success)
			}
		})
	}
}

func TestSSOEmployeeEmailFederation(t *testing.T) {
	const email = "employee@example.test"
	for _, tc := range []struct {
		name             string
		claims, userinfo map[string]any
		want             string
		verified         bool
	}{
		{"Feishu userinfo verifies token email", map[string]any{"Email": "Employee@Example.Test", "EmailVerified": false}, map[string]any{"email": email, "email_verified": true}, email, true},
		{"verification without address", map[string]any{"Email": email, "EmailVerified": false}, map[string]any{"email_verified": true}, email, false},
		{"verified token conflicts with userinfo", map[string]any{"email": email, "email_verified": true}, map[string]any{"Email": "other@example.test"}, "", false},
		{"neither document verifies", map[string]any{"email": email}, map[string]any{"Email": email, "emailVerified": false}, email, false},
		{"both omit verification", map[string]any{"email": email}, map[string]any{"Email": email}, email, false},
		{"conflicting verification aliases", nil, map[string]any{"email": email, "EMAIL_VERIFIED": "TRUE", "emailVerified": false}, email, false},
		{"invalid verification type", nil, map[string]any{"Email": email, "EmailVerified": []any{true}}, email, false},
		{"case insensitive token fields", map[string]any{"EMAIL": email, "EMAILVERIFIED": "TrUe"}, nil, email, true},
		{"conflicting email aliases", nil, map[string]any{"email": email, "EMAIL": "other@example.test", "EmailVerified": true}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address, verified := employeeEmail(tc.claims, tc.userinfo)
			if address != tc.want || verified != tc.verified {
				t.Errorf("employeeEmail returned (%q, %t), want (%q, %t)", address, verified, tc.want, tc.verified)
			}
		})
	}
}

func TestSSOUserinfoBindingAndForbiddenAliases(t *testing.T) {
	h := newSSOHarness(t)
	for _, sub := range []any{nil, "", " ", "subject-alice ", " subject-alice", 42, "subject-other"} {
		data := map[string]any{}
		if sub != nil {
			data["sub"] = sub
		}
		h.idp.setUserinfo(data)
		loc, _, err := h.callbackLocation()
		if err != nil || !strings.Contains(loc, "sso_error=provider") {
			t.Fatal("userinfo subject accepted")
		}
	}
	for _, value := range []any{true, 1, "1", "true", nil, "off", 2, []any{}, map[string]any{}} {
		for _, key := range []string{"isForbidden", "IsForbidden", "is_forbidden", "ISFORBIDDEN", "Is_FoRbIdDeN"} {
			doc := map[string]any{key: value}
			if !employeeForbidden(doc) {
				t.Fatal("invalid prohibition accepted", key)
			}
		}
	}
	for _, v := range []any{false, float64(0), json.Number("0"), "0", "false"} {
		if employeeForbidden(map[string]any{"isForbidden": v}) {
			t.Fatal("false prohibition")
		}
	}
	for _, location := range []string{"token", "userinfo"} {
		h.idp.mutate = func(c map[string]any) {
			c["isForbidden"] = false
			if location == "token" {
				c["ISFORBIDDEN"] = 1
			}
		}
		info := map[string]any{"sub": "subject-alice", "isForbidden": false}
		if location == "userinfo" {
			info["Is_FoRbIdDeN"] = 1
		}
		h.idp.setUserinfo(info)
		loc, _, err := h.callbackLocation()
		if err != nil || !strings.Contains(loc, "sso_error=forbidden") {
			t.Fatalf("%s prohibition bypass", location)
		}
	}
	if h.server.ssoService().sessions.count() != 0 {
		t.Fatal("invalid claims issued session")
	}
}

func TestSSOVerifiedDomains(t *testing.T) {
	h := newSSOHarness(t)
	h.env[ssoAllowedDomainsEnv] = ", ,"
	if _, err := loadSSOConfig(mapEnv(h.env)); err == nil {
		t.Fatal("empty configured domain list disabled verification")
	}
	h.env[ssoAllowedDomainsEnv] = "singularity-x.ai"
	h.idp.setUserinfo(map[string]any{"sub": "subject-alice"})
	for _, tc := range []struct {
		email    string
		verified bool
	}{{"", true}, {"alice@team.singularity-x.ai", true}, {"Alice <alice@singularity-x.ai>", true}, {`"alice"@singularity-x.ai`, true}, {`"a@b"@singularity-x.ai`, true}, {"alice@singularity-x.ai", false}} {
		h.idp.mutate = func(c map[string]any) { c["email"], c["email_verified"] = tc.email, tc.verified }
		loc, _, err := h.callbackLocation()
		if err != nil || !strings.Contains(loc, "sso_error=domain") {
			t.Fatal("invalid domain or verification accepted")
		}
	}
}

func TestSSOAtomicMappings(t *testing.T) {
	first := ssoEmployeeIdentity{Sub: "one", Email: "one@example.test", Accounts: []ssoEmployeeAccount{{ssoTestAccountA, "one-box@example.test"}}}
	for _, conflict := range []string{"subject", "email", "owner", "mailbox", "legacy", "duplicate field", "version"} {
		second := ssoEmployeeIdentity{Subject: "two", Email: "two@example.test", Accounts: []ssoEmployeeAccount{{ssoTestAccountB, "two-box@example.test"}}}
		file := mailIdentityFile{Version: 2}
		switch conflict {
		case "subject":
			second.Subject = first.Sub
		case "email":
			second.Email = strings.ToUpper(first.Email)
		case "owner":
			second.Accounts = first.Accounts
		case "mailbox":
			second.Accounts[0].AccountID = ssoTestAccountA
		case "legacy":
			file.Accounts = map[string]string{ssoTestAccountA: "another@example.test"}
		case "duplicate field":
			second.Sub = "three"
		case "version":
			file.Version = 1
		}
		file.Employees = []ssoEmployeeIdentity{first, second}
		profile := t.TempDir()
		if err := writePrivate(filepath.Join(profile, mailIdentityFileName), file); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadMailIdentityConfig(profile)
		if err == nil || len(cfg.Employees)+len(cfg.Accounts)+len(cfg.TestAccounts) != 0 {
			t.Errorf("partial snapshot: %s", conflict)
		}
	}
	for _, raw := range []string{`{"a":"one","a":"two"}`, `{"employees":[],"Employees":[]}`, `[{"sub":"one","sub":"two"}]`} {
		if uniqueMappingKeys(json.NewDecoder(strings.NewReader(raw))) {
			t.Fatal("ambiguous mapping accepted")
		}
	}
	for _, id := range []string{".", ".."} {
		if validMailTaskID(id) {
			t.Fatal("dot segment accepted")
		}
	}
}

func TestSSOBoundedStores(t *testing.T) {
	now := time.Now()
	store := newSSOStore()
	store.now = func() time.Time { return now }
	var token, state string
	for i := 0; i < ssoMaxSessions; i++ {
		token = store.create(ssoSession{})
		if token == "" {
			t.Fatal("early session limit")
		}
	}
	if store.create(ssoSession{}) != "" {
		t.Fatal("unbounded sessions")
	}
	for i := 0; i < ssoMaxPending; i++ {
		state = store.begin("n", "v", "/")
		if state == "" {
			t.Fatal("early pending limit")
		}
	}
	if store.begin("n", "v", "/") != "" {
		t.Fatal("unbounded pending state")
	}
	if _, ok := store.consume(state); !ok {
		t.Fatal("pending flow evicted")
	}
	if store.begin("n", "v", "/") != "" {
		t.Fatal("burst limit bypassed")
	}
	if _, ok := store.get(token); !ok {
		t.Fatal("login starts evicted a live session")
	}
	now = now.Add(ssoSessionLifetime)
	if store.begin("n", "v", "/") == "" || len(store.pending) != 1 || store.create(ssoSession{}) == "" || store.count() != 1 {
		t.Fatal("expired entries not reclaimed")
	}
}

func TestSSORedirectsAndSecureCookies(t *testing.T) {
	var followed atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Add(1) }))
	defer sink.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, sink.URL, 307) }))
	defer redirect.Close()
	o := newSSOOIDC(ssoConfig{issuer: redirect.URL})
	ctx := context.Background()
	if _, err := o.metadata(ctx); err == nil {
		t.Fatal("discovery redirect followed")
	}
	o.discovery = ssoDiscovery{AuthorizationEndpoint: redirect.URL, TokenEndpoint: redirect.URL, JWKSURI: redirect.URL, UserinfoEndpoint: redirect.URL}
	o.discovered = time.Now()
	if _, err := o.fetchJWKS(ctx); err == nil {
		t.Fatal("JWKS redirect")
	}
	if _, err := o.exchangeCode(ctx, "fixture", "fixture", ""); err == nil {
		t.Fatal("token redirect")
	}
	if _, err := o.userinfo(ctx, "fixture"); err == nil || followed.Load() != 0 {
		t.Fatal("userinfo redirect")
	}
	o.discovery.UserinfoEndpoint = ""
	if info, err := o.userinfo(ctx, ""); err != nil || info != nil {
		t.Fatal("optional userinfo endpoint")
	}
	for _, tc := range []struct {
		scheme      string
		tls, secure bool
	}{{"https", false, true}, {"http", true, true}, {"http", false, false}} {
		h := newSSOHarness(t)
		h.env[ssoRedirectURLEnv] = tc.scheme + "://localhost/api/sso/callback"
		r := httptest.NewRequest("GET", h.app.URL, nil)
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		w := httptest.NewRecorder()
		h.server.ssoLogin(w, r)
		cookies := w.Result().Cookies()
		w = httptest.NewRecorder()
		h.server.setSSOCookie(w, r, "fixture")
		h.server.clearSSOCookies(w, r)
		cookies = append(cookies, w.Result().Cookies()...)
		if len(cookies) != 4 {
			t.Fatal("expected state, session and two clear cookies")
		}
		for _, c := range cookies {
			if c.Secure != tc.secure || !c.HttpOnly || c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
				t.Fatal("incorrect cookie attributes")
			}
		}
	}
}

func TestSSOStrictJWTClaims(t *testing.T) {
	h := newSSOHarness(t)
	o := h.server.ssoService().oidc
	for _, tc := range []struct {
		key   string
		value any
		ok    bool
	}{
		{"aud", []string{o.config.clientID, "other"}, false}, {"aud", []any{o.config.clientID, 3}, false}, {"azp", 12, false}, {"azp", "", false}, {"azp", "other", false}, {"azp", o.config.clientID, true}, {"iss", o.config.issuer + "/", false}, {"iat", "12345", false}, {"nbf", nil, false}, {"nbf", "later", false}, {"exp", true, false},
	} {
		claims := map[string]any{"iss": o.config.issuer, "sub": "employee", "aud": o.config.clientID, "nonce": "n", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		claims[tc.key] = tc.value
		token := signFakeJWT(t, h.idp.key, h.idp.kid, claims)
		if _, err := o.verifyIDToken(context.Background(), token, "n"); (err == nil) != tc.ok {
			t.Error("claim policy", tc.key)
		}
		claims["aud"] = []string{o.config.clientID, "other"}
		claims["azp"] = o.config.clientID
		if tc.key == "aud" {
			if _, err := o.verifyIDToken(context.Background(), signFakeJWT(t, h.idp.key, h.idp.kid, claims), "n"); err != nil {
				t.Error("valid authorized party")
			}
		}
	}
	d := ssoDiscovery{Issuer: o.config.issuer + "/", AuthorizationEndpoint: o.config.issuer, TokenEndpoint: o.config.issuer, JWKSURI: o.config.issuer}
	if err := o.validateDiscovery(d); err == nil {
		t.Fatal("issuer normalized")
	}
	if _, err := o.verifyIDToken(context.Background(), signFakeJWT(t, h.idp.key, "", map[string]any{}), "n"); err == nil {
		t.Fatal("empty kid")
	}
}

func TestSSOJWKSRefreshPolicy(t *testing.T) {
	key := mustRSAKey(t)
	jwk := ssoJWK{Kty: "RSA", Kid: "current", Use: "sig", N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()), E: "AQAB"}
	var calls atomic.Int32
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if unavailable.Load() {
			w.WriteHeader(503)
			return
		}
		writeFakeJSON(w, ssoJWKS{Keys: []ssoJWK{jwk}})
	}))
	defer server.Close()
	now := time.Now()
	o := newSSOOIDC(ssoConfig{})
	o.now = func() time.Time { return now }
	o.discovery = ssoDiscovery{AuthorizationEndpoint: server.URL, JWKSURI: server.URL}
	o.discovered = now.Add(24 * time.Hour)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := o.verificationKey(ctx, "current"); err != nil {
				t.Error("valid key")
			}
		}()
	}
	wg.Wait()
	for i := 0; i < 32; i++ {
		if _, err := o.verificationKey(ctx, fmt.Sprint(i)); err == nil {
			t.Fatal("unknown kid")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 refreshes, got %d", calls.Load())
	}
	unavailable.Store(true)
	now = now.Add(ssoJWKSTTL)
	for i := 0; i < 3; i++ {
		if _, err := o.verificationKey(ctx, "current"); err != nil {
			t.Fatal("bounded stale key unavailable")
		}
	}
	if calls.Load() != 3 {
		t.Fatal("failed refresh cooldown")
	}
	now = now.Add(ssoJWKSMaxAge)
	if _, err := o.verificationKey(ctx, "current"); err == nil {
		t.Fatal("unbounded stale key")
	}
	for _, variant := range []string{"duplicate", "enc", "EC", "blank"} {
		set := []ssoJWK{jwk}
		switch variant {
		case "duplicate":
			set = append(set, jwk)
		case "enc":
			set[0].Use = "enc"
		case "EC":
			set[0].Kty = "EC"
		case "blank":
			set[0].Kid = ""
		}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeFakeJSON(w, ssoJWKS{Keys: set}) }))
		o.discovery.JWKSURI = upstream.URL
		if _, err := o.fetchJWKS(ctx); err == nil {
			t.Error("ineligible key set", variant)
		}
		upstream.Close()
	}
}

func TestSSOFailureReleasesPendingState(t *testing.T) {
	h := newSSOHarness(t)
	h.server.ssoService().oidc.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, context.Canceled })
	response := h.request("GET", "/api/sso/login", "", "")
	location, _ := url.Parse(response.Header.Get("Location"))
	if location.Query().Get("sso_error") != "provider" || len(h.server.ssoService().sessions.pending) != 0 {
		t.Fatal("failed start retained state")
	}
}
