package workbench

import (
	"encoding/json"
	"github.com/Lee-xeo/Claude-Cage/internal/managedproxy"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	ssoTestAccountA = "aaaaaaaaaaaaaaaaaaaaaaaa"
	ssoTestAccountB = "bbbbbbbbbbbbbbbbbbbbbbbb"
)

// ssoHarness wires a workbench to a fake OIDC provider and a temporary
// administrator-owned identity file. It never uses real employee data.
type ssoHarness struct {
	t        *testing.T
	server   *Server
	app      *httptest.Server
	idp      *fakeSSOIdP
	client   *http.Client
	mail     *fakeMailWatch
	env      map[string]string
	identity string
}

func newSSOHarness(t *testing.T) *ssoHarness {
	t.Helper()
	harness := &ssoHarness{t: t, server: testServer(t), env: map[string]string{}}
	harness.server.remote = newRemoteGateway(harness.server.profile)
	t.Cleanup(harness.server.remote.close)
	// The handler validates the Host header against s.origin, so serve it from
	// a real loopback listener and adopt that origin for cookies and redirects.
	harness.app = httptest.NewServer(harness.server.handler())
	t.Cleanup(harness.app.Close)
	harness.server.origin = harness.app.URL
	writeMailAccountTwo(t, harness.server)
	harness.identity = writeSSOIdentityFile(t, harness.server.profile)
	harness.mail = newFakeMailWatch(testTime())
	tasks := newMailTaskStore(harness.server.profile, harness.mail)
	tasks.now = func() time.Time { return testTime() }
	harness.server.mailCtl = &mailController{
		configured:   true,
		service:      harness.mail,
		tasks:        tasks,
		identities:   map[string]string{ssoTestAccountA: "alice+claude@singularity-x.ai", ssoTestAccountB: "bob+claude@singularity-x.ai"},
		testAccounts: map[string]bool{ssoTestAccountA: true},
		messages:     newMailMessageStore(harness.server.profile),
	}
	writeSSOMessageFixture(t, harness.server.profile, ssoTestAccountA, "alice-cage-pilot.eml")
	writeSSOMessageFixture(t, harness.server.profile, ssoTestAccountB, "bob-cage-pilot.eml")
	harness.idp = newFakeSSOIdP(t, "cage-test-client", harness.server.origin+"/api/sso/callback")
	harness.env = map[string]string{
		"CAGE_SSO_ENABLED":         "1",
		"CAGE_SSO_ISSUER":          harness.idp.url(),
		"CAGE_SSO_CLIENT_ID":       "cage-test-client",
		"CAGE_SSO_REDIRECT_URL":    harness.server.origin + "/api/sso/callback",
		"CAGE_SSO_ALLOWED_DOMAINS": "singularity-x.ai",
	}
	resolver := &fakeBindingResolver{}
	for _, name := range []string{"alice", "bob"} {
		email := name + "@singularity-x.ai"
		resolver.set(email, mailBindingResolution{SSOEmail: email, ClaudeEmail: name + "+claude@singularity-x.ai", Activated: true})
	}
	harness.server.mailCtl.bindingResolver = resolver
	cfg, err := loadConfig(harness.server.configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ExitPolicy.Mode = "dynamic"
	cfg.ExitPolicy.Scope = "country"
	cfg.ExitPolicy.CountryCode = "MY"
	if err := writePrivate(harness.server.configPath, cfg); err != nil {
		t.Fatal(err)
	}
	store, err := managedproxy.Load(harness.server.profile)
	if err != nil {
		t.Fatal(err)
	}
	harness.env["CAGE_TEAM_PROXY_NODE_ID"] = store.Selected
	harness.server.lifetimeContext()
	t.Cleanup(harness.server.lifeCancel)
	harness.server.envLookup = func(key string) (string, bool) {
		value, ok := harness.env[key]
		return value, ok
	}
	harness.client = &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return harness
}

// newFlowClient returns a fresh cookie jar so each login starts without a
// previous employee session.
func (h *ssoHarness) newFlowClient() *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return &http.Client{
		Jar:     jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func writeMailAccountTwo(t *testing.T, s *Server) {
	t.Helper()
	list := claudeAccountList{Accounts: []claudeAccount{
		{ID: ssoTestAccountA, Source: "managed", Label: "Alice Claude", Number: 1, Status: "ready", BrowserProfile: true, DesktopInstanceID: ssoTestAccountA},
		{ID: ssoTestAccountB, Source: "managed", Label: "Bob Claude", Number: 2, Status: "ready", BrowserProfile: true, DesktopInstanceID: ssoTestAccountB},
	}}
	if err := writePrivate(filepath.Join(s.profile, "claude-accounts.json"), list); err != nil {
		t.Fatal(err)
	}
}

func writeSSOIdentityFile(t *testing.T, profile string) string {
	t.Helper()
	document := map[string]any{
		"version": 2,
		"accounts": map[string]string{
			ssoTestAccountA: "alice+claude@singularity-x.ai",
			ssoTestAccountB: "bob+claude@singularity-x.ai",
		},
		"test_accounts": []string{ssoTestAccountA},
		"employees": []map[string]any{
			{
				"subject": "subject-alice", "email": "alice@singularity-x.ai", "display_name": "Alice Chen",
				"accounts": []map[string]string{{"account_id": ssoTestAccountA, "mailbox": "alice+claude@singularity-x.ai"}},
			},
			{
				"subject": "subject-bob", "email": "bob@singularity-x.ai", "display_name": "Bob Li",
				"accounts": []map[string]string{{"account_id": ssoTestAccountB, "mailbox": "bob+claude@singularity-x.ai"}},
			},
		},
	}
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(profile, mailIdentityFileName)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeSSOMessageFixture(t *testing.T, profile, account, name string) {
	t.Helper()
	fixture, err := os.ReadFile("testdata/mail/test-cage-pilot.eml")
	if err != nil {
		t.Fatal(err)
	}
	recipient := strings.Split(name, "-")[0] + "+claude@singularity-x.ai"
	fixture = []byte(strings.ReplaceAll(string(fixture), "test-recipient@example.com", recipient))
	dir := filepath.Join(profile, mailMessageDirName, mailMessagesDirName, mailboxPartition(recipient), account)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *ssoHarness) loginAs(sub, email, display string) string {
	h.t.Helper()
	h.idp.mu.Lock()
	h.idp.mutate = func(claims map[string]any) {
		claims["sub"] = sub
		claims["email"] = email
		if display != "" {
			claims["displayName"] = display
		}
	}
	h.idp.mu.Unlock()
	h.idp.setUserinfo(map[string]any{"sub": sub, "email": email, "displayName": display, "title": "Engineer"})
	token, err := h.loginWithMutate()
	if err != nil {
		h.t.Fatalf("login as %s: %v", email, err)
	}
	return token
}

// loginWithMutate drives the real authorization-code + PKCE flow through the
// fake provider and returns the SSO session cookie value.
func (h *ssoHarness) loginWithMutate() (string, error) {
	h.t.Helper()
	client := h.newFlowClient()
	loginURL := h.server.origin + "/api/sso/login?return=" + url.QueryEscape("/workspace")
	request, _ := http.NewRequest(http.MethodGet, loginURL, nil)
	request.AddCookie(&http.Cookie{Name: h.server.cookieName(), Value: h.server.session})
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		return "", &ssoTestError{"login status", response.StatusCode}
	}
	authorizeURL := response.Header.Get("Location")
	request, _ = http.NewRequest(http.MethodGet, authorizeURL, nil)
	response, err = client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		return "", &ssoTestError{"authorize status", response.StatusCode}
	}
	callbackURL := response.Header.Get("Location")
	request, _ = http.NewRequest(http.MethodGet, callbackURL, nil)
	response, err = client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		return "", &ssoTestError{"callback status", response.StatusCode}
	}
	for _, cookie := range response.Cookies() {
		if cookie.Name == h.server.ssoCookieName() && cookie.Value != "" {
			return cookie.Value, nil
		}
	}
	return "", &ssoTestError{"missing sso cookie", response.StatusCode}
}

type ssoTestError struct {
	step   string
	status int
}

func (e *ssoTestError) Error() string { return e.step + " was not a redirect" }

// callbackLocation performs the callback step for a given login and returns
// the redirect target so tests can assert the safe return path.
func (h *ssoHarness) callbackLocation() (string, *http.Response, error) {
	h.t.Helper()
	client := h.newFlowClient()
	loginURL := h.server.origin + "/api/sso/login?return=" + url.QueryEscape("/workspace")
	request, _ := http.NewRequest(http.MethodGet, loginURL, nil)
	request.AddCookie(&http.Cookie{Name: h.server.cookieName(), Value: h.server.session})
	response, err := client.Do(request)
	if err != nil {
		return "", nil, err
	}
	response.Body.Close()
	authorizeURL := response.Header.Get("Location")
	request, _ = http.NewRequest(http.MethodGet, authorizeURL, nil)
	response, err = client.Do(request)
	if err != nil {
		return "", nil, err
	}
	response.Body.Close()
	callbackURL := response.Header.Get("Location")
	request, _ = http.NewRequest(http.MethodGet, callbackURL, nil)
	response, err = client.Do(request)
	if err != nil {
		return "", nil, err
	}
	defer response.Body.Close()
	return response.Header.Get("Location"), response, nil
}

func (h *ssoHarness) request(method, path, ssoToken, body string) *ssoResponse {
	h.t.Helper()
	return h.requestWithConnection(method, path, ssoToken, body, "local")
}

func (h *ssoHarness) requestWithConnection(method, path, ssoToken, body, connection string) *ssoResponse {
	h.t.Helper()
	request, _ := http.NewRequest(method, h.server.origin+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", h.server.origin)
	request.Header.Set(connectionHeader, connection)
	request.AddCookie(&http.Cookie{Name: h.server.cookieName(), Value: h.server.session})
	if ssoToken != "" {
		request.AddCookie(&http.Cookie{Name: h.server.ssoCookieName(), Value: ssoToken})
	}
	response, err := h.client.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer response.Body.Close()
	var payload []byte
	buffer := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	for {
		n, readErr := response.Body.Read(chunk)
		buffer = append(buffer, chunk[:n]...)
		if readErr != nil {
			break
		}
	}
	payload = buffer
	return &ssoResponse{Code: response.StatusCode, Body: string(payload), Header: response.Header}
}

type ssoResponse struct {
	Code   int
	Body   string
	Header http.Header
}

func (h *ssoHarness) status(ssoToken string) ssoStatusView {
	h.t.Helper()
	response := h.request(http.MethodGet, "/api/sso/status", ssoToken, "")
	if response.Code != http.StatusOK {
		h.t.Fatalf("status: %d %s", response.Code, response.Body)
	}
	var view ssoStatusView
	if err := json.Unmarshal([]byte(response.Body), &view); err != nil {
		h.t.Fatal(err)
	}
	return view
}

func TestSSOConfigDefaultsOffAndValidates(t *testing.T) {
	config, err := loadSSOConfig(func(string) (string, bool) { return "", false })
	if err != nil || config.enabled {
		t.Fatalf("SSO must default off: %+v %v", config, err)
	}
	lookup := mapEnv(map[string]string{"CAGE_SSO_ENABLED": "1"})
	if _, err := loadSSOConfig(lookup); err == nil {
		t.Fatal("enabled SSO without client id accepted")
	}
	config, err = loadSSOConfig(mapEnv(map[string]string{
		"CAGE_SSO_ENABLED":         "true",
		"CAGE_SSO_CLIENT_ID":       "client",
		"CAGE_SSO_REDIRECT_URL":    "http://localhost:17777/api/sso/callback",
		"CAGE_SSO_ALLOWED_DOMAINS": "@singularity-x.ai, Example.COM",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if config.issuer != ssoDefaultIssuer || config.emailAllowedDomain("a@team.singularity-x.ai") || !config.emailAllowedDomain("a@singularity-x.ai") || config.emailAllowedDomain("a@evil.example") {
		t.Fatal("issuer or allowed domain mismatch")
	}
	if len(config.scopes) != 3 || config.scopes[0] != "openid" {
		t.Fatalf("scopes: %+v", config.scopes)
	}
	for raw, want := range map[string]string{
		"/workspace":          "/workspace",
		"https://evil.test/x": "/",
		"//evil.test/x":       "/",
		"/\\evil":             "/",
		"javascript:alert(1)": "/",
		"":                    "/",
	} {
		if got := safeSSOReturnPath(raw); got != want {
			t.Fatalf("return %q => %q want %q", raw, got, want)
		}
	}
}

func mapEnv(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestSSOLoginSessionAndLogout(t *testing.T) {
	h := newSSOHarness(t)
	view := h.status("")
	if !view.Enabled || view.Authenticated {
		t.Fatalf("initial status: %+v", view)
	}
	token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
	if token == "" {
		t.Fatal("login did not return an sso cookie")
	}
	view = h.status(token)
	if !view.Authenticated || view.Employee == nil || view.Employee.Email != "alice@singularity-x.ai" ||
		view.Employee.DisplayName != "Alice Chen" || len(view.Employee.Accounts) != 1 ||
		view.Employee.Accounts[0].AccountID != ssoTestAccountA ||
		view.Employee.Accounts[0].Mailbox != "alice+claude@singularity-x.ai" {
		t.Fatalf("employee status: %+v", view.Employee)
	}
	body, _ := json.Marshal(view)
	for _, secret := range []string{"fake-access-token", "code-", h.idp.key.D.String()} {
		if strings.Contains(string(body), secret) {
			t.Fatal("status included a confidential field")
		}
	}
	// Logout removes the server-side session and clears the cookie.
	response := h.request(http.MethodPost, "/api/sso/logout", token, "")
	if response.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", response.Code, response.Body)
	}
	if view := h.status(token); view.Authenticated {
		t.Fatal("logged-out token still authenticated")
	}
	cleared := false
	for _, cookie := range response.Header.Values("Set-Cookie") {
		if strings.Contains(cookie, h.server.ssoCookieName()+"=") && strings.Contains(cookie, "Max-Age=0") {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("logout did not expire the session cookie")
	}
}

func TestSSORejectsForbiddenDomainUnmappedAndBadClaims(t *testing.T) {
	cases := []struct {
		name     string
		sub      string
		email    string
		userinfo map[string]any
		mutate   func(map[string]any)
		code     string
	}{
		{name: "forbidden", sub: "subject-alice", email: "alice@singularity-x.ai", code: "forbidden",
			userinfo: map[string]any{"sub": "subject-alice", "email": "alice@singularity-x.ai", "isForbidden": true}},
		{name: "domain", sub: "subject-alice", email: "alice@evil.example", code: "domain"},
		{name: "unmapped", sub: "subject-other", email: "other@singularity-x.ai", code: "unassigned"},
		{name: "nonce", sub: "subject-alice", email: "alice@singularity-x.ai", code: "provider",
			mutate: func(claims map[string]any) { claims["nonce"] = "tampered-nonce" }},
		{name: "expired", sub: "subject-alice", email: "alice@singularity-x.ai", code: "provider",
			mutate: func(claims map[string]any) { claims["exp"] = time.Now().Add(-time.Hour).Unix() }},
		{name: "issuer", sub: "subject-alice", email: "alice@singularity-x.ai", code: "provider",
			mutate: func(claims map[string]any) { claims["iss"] = "https://evil.example" }},
		{name: "audience", sub: "subject-alice", email: "alice@singularity-x.ai", code: "provider",
			mutate: func(claims map[string]any) { claims["aud"] = "another-client" }},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newSSOHarness(t)
			h.idp.mu.Lock()
			h.idp.mutate = func(claims map[string]any) {
				claims["sub"] = testCase.sub
				claims["email"] = testCase.email
				if testCase.mutate != nil {
					testCase.mutate(claims)
				}
			}
			h.idp.mu.Unlock()
			userinfo := testCase.userinfo
			if userinfo == nil {
				userinfo = map[string]any{"sub": testCase.sub, "email": testCase.email, "displayName": "Test"}
			}
			h.idp.setUserinfo(userinfo)
			location, response, err := h.callbackLocation()
			if err != nil {
				t.Fatal(err)
			}
			if testCase.code == "unassigned" {
				if response.StatusCode != 302 || h.server.ssoService().sessions.count() != 1 {
					t.Fatal("verified identity should see activation page")
				}
				for _, cookie := range response.Cookies() {
					if cookie.Name == h.server.ssoCookieName() && cookie.Value != "" {
						if got := h.request("GET", "/api/mail", cookie.Value, ""); got.Code != 403 {
							t.Fatalf("got %d, %s", got.Code, got.Body)
						}
						return
					}
				}
				t.Fatal("missing activation cookie")
			}
			if !strings.Contains(location, "sso_error="+testCase.code) {
				t.Fatalf("wrong redirect for %s", testCase.code)
			}
		})
	}
}

func TestSSORejectsTamperedSignatureAndReplayedState(t *testing.T) {
	h := newSSOHarness(t)
	h.idp.breakSignature()
	location, _, err := h.callbackLocation()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(location, "sso_error=provider") {
		t.Fatalf("tampered signature accepted: %q", location)
	}
}

func TestSSORejectsMismatchedAndReplayedState(t *testing.T) {
	h := newSSOHarness(t)
	client := h.newFlowClient()
	// No state cookie at all.
	response := h.request(http.MethodGet, "/api/sso/callback?code=x&state=guess", "", "")
	if response.Code != http.StatusFound || !strings.Contains(response.Header.Get("Location"), "sso_error=state") {
		t.Fatalf("state binding missing, HTTP %d", response.Code)
	}
	// A valid flow followed by replaying the same callback URL.
	loginURL := h.server.origin + "/api/sso/login?return=/workspace"
	request, _ := http.NewRequest(http.MethodGet, loginURL, nil)
	request.AddCookie(&http.Cookie{Name: h.server.cookieName(), Value: h.server.session})
	loginResponse, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	loginResponse.Body.Close()
	authorizeRequest, _ := http.NewRequest(http.MethodGet, loginResponse.Header.Get("Location"), nil)
	authorizeResponse, err := client.Do(authorizeRequest)
	if err != nil {
		t.Fatal(err)
	}
	authorizeResponse.Body.Close()
	callbackURL := authorizeResponse.Header.Get("Location")
	firstRequest, _ := http.NewRequest(http.MethodGet, callbackURL, nil)
	firstResponse, err := client.Do(firstRequest)
	if err != nil {
		t.Fatal(err)
	}
	firstResponse.Body.Close()
	if firstResponse.Header.Get("Location") != "/workspace" {
		t.Fatal("first callback destination mismatch")
	}
	replay, _ := http.NewRequest(http.MethodGet, callbackURL, nil)
	replayResponse, err := client.Do(replay)
	if err != nil {
		t.Fatal(err)
	}
	replayResponse.Body.Close()
	if location := replayResponse.Header.Get("Location"); !strings.Contains(location, "sso_error=state") {
		t.Fatal("replayed state accepted")
	}
}

func TestSSOOpenRedirectRejected(t *testing.T) {
	h := newSSOHarness(t)
	h.idp.setUserinfo(map[string]any{"sub": "subject-alice", "email": "alice@singularity-x.ai", "displayName": "Alice"})
	for _, target := range []string{"https://evil.example/", "//evil.example/", "/\\evil.example"} {
		client := h.newFlowClient()
		request, _ := http.NewRequest(http.MethodGet, h.server.origin+"/api/sso/login?return="+url.QueryEscape(target), nil)
		request.AddCookie(&http.Cookie{Name: h.server.cookieName(), Value: h.server.session})
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		authorizeRequest, _ := http.NewRequest(http.MethodGet, response.Header.Get("Location"), nil)
		authorizeResponse, err := client.Do(authorizeRequest)
		if err != nil {
			t.Fatal(err)
		}
		authorizeResponse.Body.Close()
		callbackRequest, _ := http.NewRequest(http.MethodGet, authorizeResponse.Header.Get("Location"), nil)
		callbackResponse, err := client.Do(callbackRequest)
		if err != nil {
			t.Fatal(err)
		}
		callbackResponse.Body.Close()
		if location := callbackResponse.Header.Get("Location"); location != "/" {
			t.Fatalf("open redirect %q => %q", target, location)
		}
	}
}

func TestSSOMailIsScopedToTheEmployee(t *testing.T) {
	h := newSSOHarness(t)
	// The scoping test exercises the ordinary task route, so account A is not
	// a test account here.
	h.server.mailCtl.testAccounts = map[string]bool{}
	aliceToken := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
	bobToken := h.loginAs("subject-bob", "bob@singularity-x.ai", "Bob Li")

	// Unauthenticated requests are 401, never a partial result.
	if response := h.request(http.MethodGet, "/api/mail", "", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated mail: %d", response.Code)
	}
	if response := h.request(http.MethodPost, "/api/mail/accounts/"+ssoTestAccountA+"/tasks", "", `{}`); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated task: %d", response.Code)
	}

	var view mailStateView
	response := h.request(http.MethodGet, "/api/mail", aliceToken, "")
	if response.Code != http.StatusOK {
		t.Fatalf("alice mail: %d %s", response.Code, response.Body)
	}
	if err := json.Unmarshal([]byte(response.Body), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Accounts) != 1 || view.Accounts[0].AccountID != ssoTestAccountA ||
		view.Accounts[0].Mailbox != "alice+claude@singularity-x.ai" || len(view.Accounts[0].Messages) != 1 {
		t.Fatalf("alice accounts: %+v", view.Accounts)
	}

	// Alice can create her own task and read her own original.
	response = h.request(http.MethodPost, "/api/mail/accounts/"+ssoTestAccountA+"/tasks", aliceToken, `{}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("alice create: %d %s", response.Code, response.Body)
	}
	var task mailTaskState
	if err := json.Unmarshal([]byte(response.Body), &task); err != nil {
		t.Fatal(err)
	}
	if task.Recipient != "alice+claude@singularity-x.ai" {
		t.Fatalf("task recipient %q", task.Recipient)
	}
	if response := h.request(http.MethodGet, "/api/mail/accounts/"+ssoTestAccountA+"/messages/alice-cage-pilot", aliceToken, ""); response.Code != http.StatusOK {
		t.Fatalf("alice message: %d %s", response.Code, response.Body)
	}

	// Cross-employee account IDs, messages and tasks are 403.
	if response := h.request(http.MethodPost, "/api/mail/accounts/"+ssoTestAccountB+"/tasks", aliceToken, `{}`); response.Code != http.StatusForbidden {
		t.Fatalf("cross task: %d %s", response.Code, response.Body)
	}
	if response := h.request(http.MethodGet, "/api/mail/accounts/"+ssoTestAccountB+"/messages/bob-cage-pilot", aliceToken, ""); response.Code != http.StatusForbidden {
		t.Fatalf("cross message: %d", response.Code)
	}
	if response := h.request(http.MethodPost, "/api/mail/accounts/"+ssoTestAccountB+"/messages/bob-cage-pilot/open-link", aliceToken, `{"url":"https://example.com/cage-pilot/TEST-0001"}`); response.Code != http.StatusForbidden {
		t.Fatalf("cross open-link: %d", response.Code)
	}
	if response := h.request(http.MethodPost, "/api/mail/accounts/"+ssoTestAccountB+"/sync", aliceToken, `{}`); response.Code != http.StatusForbidden {
		t.Fatalf("cross sync: %d", response.Code)
	}

	// Bob sees only his own account.
	response = h.request(http.MethodGet, "/api/mail", bobToken, "")
	if err := json.Unmarshal([]byte(response.Body), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Accounts) != 1 || view.Accounts[0].AccountID != ssoTestAccountB {
		t.Fatalf("bob accounts: %+v", view.Accounts)
	}
}

func TestSSOTestEntryIsIsolatedUnderSSO(t *testing.T) {
	h := newSSOHarness(t)
	h.env["CAGE_MAIL_TEST_ENTRY"] = "1"
	h.server.mailCtl.testEntry = true
	aliceToken := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
	bobToken := h.loginAs("subject-bob", "bob@singularity-x.ai", "Bob Li")

	if response := h.request(http.MethodPost, "/api/mail/test-tasks", bobToken, `{"account_id":"`+ssoTestAccountA+`"}`); response.Code != http.StatusForbidden {
		t.Fatalf("bob used alice's test account: %d %s", response.Code, response.Body)
	}
	if response := h.request(http.MethodPost, "/api/mail/test-tasks", "", `{"account_id":"`+ssoTestAccountA+`"}`); response.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous test entry: %d", response.Code)
	}
	// A forged recipient field is rejected outright; the server never accepts
	// a caller-chosen address.
	if response := h.request(http.MethodPost, "/api/mail/test-tasks", aliceToken, `{"account_id":"`+ssoTestAccountA+`","recipient":"attacker@example.com"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("forged recipient accepted: %d %s", response.Code, response.Body)
	}
	response := h.request(http.MethodPost, "/api/mail/test-tasks", aliceToken, `{"account_id":"`+ssoTestAccountA+`"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("alice test entry: %d %s", response.Code, response.Body)
	}
	if h.mail.lastRecipient != "alice+claude@singularity-x.ai" {
		t.Fatalf("test entry recipient was not the server mapping: %q", h.mail.lastRecipient)
	}
}

func TestSSOTestEntryDefaultsOff(t *testing.T) {
	profile := t.TempDir()
	controller := (&Server{profile: profile, envLookup: mapEnv(nil)}).newMailController()
	if controller.testEntry {
		t.Fatal("test entry enabled without CAGE_MAIL_TEST_ENTRY")
	}
}

func TestSSODisabledKeepsLocalWorkbench(t *testing.T) {
	s := testServer(t)
	writeMailAccount(t, s, ssoTestAccountA, true)
	s.mailCtl = &mailController{
		configured: true,
		identities: map[string]string{ssoTestAccountA: "alice+claude@singularity-x.ai"},
		messages:   newMailMessageStore(s.profile),
	}
	// Without SSO the previous local-session cookie still authorizes mail, and
	// no employee cookie is required.
	response := request(s, "GET", "/api/mail", "", "", true)
	if response.Code != http.StatusOK {
		t.Fatalf("baseline mail: %d %s", response.Code, response.Body)
	}
	var view ssoStatusView
	status := request(s, "GET", "/api/sso/status", "", "", true)
	if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &view) != nil || view.Enabled {
		t.Fatalf("disabled status: %d %s", status.Code, status.Body.String())
	}
}

func TestSSOClaimNamesAcceptCasdoorPascalCase(t *testing.T) {
	// Unit-level: exact lowercase, camelCase and JWT-Custom PascalCase resolve.
	claims := map[string]any{"Email": "Alice@Singularity-X.ai", "DisplayName": "Alice", "EmailVerified": true, "IsForbidden": false, "Sub": "s-1"}
	if got := claimsString(claims, "displayName", "DisplayName"); got != "Alice" {
		t.Fatalf("display name: %q", got)
	}
	if got := claimsString(claims, "sub"); got != "s-1" {
		t.Fatalf("sub: %q", got)
	}
	if email, verified := employeeEmail(claims, nil); email != "alice@singularity-x.ai" || !verified || employeeForbidden(claims) {
		t.Fatal("Casdoor identity claim names rejected")
	}

	// Integration: an IdP that exposes only PascalCase custom fields still logs
	// in, maps by email and reports the verified flag.
	h := newSSOHarness(t)
	h.idp.mu.Lock()
	h.idp.mutate = func(claims map[string]any) {
		claims["sub"] = "subject-alice"
		delete(claims, "email")
		delete(claims, "displayName")
		claims["Email"] = "alice@singularity-x.ai"
		claims["DisplayName"] = "Alice Custom"
		claims["EmailVerified"] = true
		claims["IsForbidden"] = false
	}
	h.idp.mu.Unlock()
	h.idp.setUserinfo(map[string]any{
		"sub": "subject-alice", "Email": "alice@singularity-x.ai",
		"DisplayName": "Alice Custom", "EmailVerified": true, "IsForbidden": false,
	})
	token, err := h.loginWithMutate()
	if err != nil {
		t.Fatal(err)
	}
	view := h.status(token)
	if !view.Authenticated || view.Employee == nil || view.Employee.Email != "alice@singularity-x.ai" || !view.Employee.EmailVerified {
		t.Fatalf("PascalCase claims login: %+v", view.Employee)
	}
}

func TestSSORejectsPascalCaseIsForbidden(t *testing.T) {
	h := newSSOHarness(t)
	h.idp.mu.Lock()
	h.idp.mutate = func(claims map[string]any) {
		claims["sub"] = "subject-alice"
		delete(claims, "isForbidden")
		claims["IsForbidden"] = true
	}
	h.idp.mu.Unlock()
	h.idp.setUserinfo(map[string]any{
		"sub": "subject-alice", "email": "alice@singularity-x.ai", "IsForbidden": true,
	})
	location, _, err := h.callbackLocation()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(location, "sso_error=forbidden") {
		t.Fatalf("PascalCase IsForbidden not rejected: %q", location)
	}
}

func TestSSOConfidentialClientSendsClientSecret(t *testing.T) {
	h := newSSOHarness(t)
	h.idp.mu.Lock()
	h.idp.clientSecret = "test-confidential-secret"
	h.idp.mu.Unlock()
	h.env["CAGE_SSO_CLIENT_SECRET"] = "test-confidential-secret"
	token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice")
	if token == "" || !h.status(token).Authenticated {
		t.Fatal("confidential client login failed")
	}
}

func TestSSOSessionExpiresServerSide(t *testing.T) {
	now := testTime()
	store := newSSOStore()
	store.now = func() time.Time { return now }
	token := store.create(ssoSession{Subject: "s", Email: "a@example.com", Accounts: map[string]string{ssoTestAccountA: "a@example.com"}})
	if _, ok := store.get(token); !ok {
		t.Fatal("fresh session missing")
	}
	now = now.Add(ssoSessionLifetime + time.Second)
	if _, ok := store.get(token); ok || store.count() != 0 {
		t.Fatal("expired session remained valid")
	}
}

func TestSSOJWKSRotationRefreshesKey(t *testing.T) {
	h := newSSOHarness(t)
	if token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice"); token == "" {
		t.Fatal("first login failed")
	}
	h.idp.rotateKey()
	token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice")
	if token == "" || !h.status(token).Authenticated {
		t.Fatal("login after key rotation failed")
	}
}
