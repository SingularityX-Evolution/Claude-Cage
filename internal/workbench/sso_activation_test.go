package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeBindingResolver struct {
	mu       sync.Mutex
	bindings map[string]mailBindingResolution
	err      error
}

func (f *fakeBindingResolver) set(ssoEmail string, res mailBindingResolution) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bindings == nil {
		f.bindings = map[string]mailBindingResolution{}
	}
	if res.Activated {
		res.Grant = "fixture"
	}
	f.bindings[strings.ToLower(strings.TrimSpace(ssoEmail))] = res
}

func (f *fakeBindingResolver) setError(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func (f *fakeBindingResolver) ResolveBinding(_ context.Context, ssoEmail string) (mailBindingResolution, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return mailBindingResolution{}, f.err
	}
	norm := strings.ToLower(strings.TrimSpace(ssoEmail))
	if res, ok := f.bindings[norm]; ok {
		return res, nil
	}
	return mailBindingResolution{
		Activated: false,
		SSOEmail:  norm,
		Reason:    "not_bound",
	}, nil
}

func TestSSOActivationFailClosedAutoProvisionRevokeAndIsolation(t *testing.T) {
	h := newSSOHarness(t)
	resolver := &fakeBindingResolver{}
	h.server.mailCtl.bindingResolver = resolver
	// Seed existing active binding for Alice (reuses ssoTestAccountA), leave NewEmp unbound.
	resolver.set("alice@singularity-x.ai", mailBindingResolution{
		Activated:   true,
		SSOEmail:    "alice@singularity-x.ai",
		ClaudeEmail: "alice+claude@singularity-x.ai",
		Reason:      "active",
	})

	// 1. Unactivated employee (not even in local mail-identities.json) can complete Feishu SSO,
	//    receives unactivated status, and is strictly blocked (403) with zero local fallback.
	newEmpToken := h.loginAs("subject-newemp", "newemp@singularity-x.ai", "New Emp")
	statusResp := h.request(http.MethodGet, "/api/sso/status", newEmpToken, "")
	if statusResp.Code != http.StatusOK {
		t.Fatalf("GET /api/sso/status = %d %s", statusResp.Code, statusResp.Body)
	}
	var st ssoStatusView
	if err := json.Unmarshal([]byte(statusResp.Body), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.Authenticated || st.ClaudeActivation == nil || st.ClaudeActivation.Activated || st.ClaudeActivation.Status != "unactivated" {
		t.Fatalf("unexpected unactivated status: %+v (act=%+v)", st, st.ClaudeActivation)
	}
	if len(st.Employee.Accounts) != 0 {
		t.Fatalf("unactivated employee must have 0 accounts (no local fallback), got %+v", st.Employee.Accounts)
	}

	// Restricted routes must ALL fail closed with 403 + claude_account_not_activated.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/claude-accounts", ""},
		{http.MethodPost, "/api/claude-accounts", `{"action":"refresh","id":"` + ssoTestAccountA + `"}`},
		{http.MethodGet, "/api/mail", ""},
		{http.MethodGet, "/api/browser/tabs", ""},
		{http.MethodPost, "/api/terminals", `{"kind":"claude"}`},
		{http.MethodPost, "/api/terminals/fake/login-link", `{"url":"https://claude.ai/oauth/authorize?client_id=1"}`},
		{http.MethodPost, "/api/launch", `{}`},
	} {
		resp := h.request(tc.method, tc.path, newEmpToken, tc.body)
		if resp.Code != http.StatusForbidden {
			t.Fatalf("%s %s while unactivated = %d %s, want 403", tc.method, tc.path, resp.Code, resp.Body)
		}
		var errBody map[string]any
		if err := json.Unmarshal([]byte(resp.Body), &errBody); err != nil || errBody["code"] != claudeNotActivatedErrorCode {
			t.Fatalf("%s %s error body = %s, want code=%s", tc.method, tc.path, resp.Body, claudeNotActivatedErrorCode)
		}
	}

	// GET /api/account remains available for bottom-left employee menu.
	if resp := h.request(http.MethodGet, "/api/account", newEmpToken, ""); resp.Code != http.StatusOK {
		t.Fatalf("GET /api/account while unactivated = %d %s, want 200", resp.Code, resp.Body)
	}

	// 2. Admin activates newemp -> POST /api/sso/refresh-binding auto-provisions managed account immediately.
	resolver.set("newemp@singularity-x.ai", mailBindingResolution{
		Activated:   true,
		SSOEmail:    "newemp@singularity-x.ai",
		ClaudeEmail: "newemp.claude@nadiguamusang.com",
		Reason:      "active",
	})
	refResp := h.request(http.MethodPost, "/api/sso/refresh-binding", newEmpToken, `{}`)
	if refResp.Code != http.StatusOK {
		t.Fatalf("POST /api/sso/refresh-binding = %d %s", refResp.Code, refResp.Body)
	}
	var refView ssoStatusView
	if err := json.Unmarshal([]byte(refResp.Body), &refView); err != nil {
		t.Fatalf("decode refresh view: %v", err)
	}
	if refView.ClaudeActivation == nil || !refView.ClaudeActivation.Activated || refView.ClaudeActivation.ClaudeEmail != "newemp.claude@nadiguamusang.com" {
		t.Fatalf("unexpected activated refresh view: %+v", refView.ClaudeActivation)
	}
	if len(refView.Employee.Accounts) != 1 || refView.Employee.Accounts[0].Mailbox != "newemp.claude@nadiguamusang.com" {
		t.Fatalf("expected 1 auto-provisioned account, got %+v", refView.Employee.Accounts)
	}
	autoAccountID := refView.Employee.Accounts[0].AccountID

	// Now /api/claude-accounts and /api/mail succeed and expose ONLY newemp's assignedEmail.
	accResp := h.request(http.MethodGet, "/api/claude-accounts", newEmpToken, "")
	if accResp.Code != http.StatusOK {
		t.Fatalf("GET /api/claude-accounts after activation = %d %s", accResp.Code, accResp.Body)
	}
	var panel claudePanel
	if err := json.Unmarshal([]byte(accResp.Body), &panel); err != nil {
		t.Fatalf("decode panel: %v", err)
	}
	if len(panel.Accounts) != 1 || panel.Accounts[0].ID != autoAccountID || panel.Accounts[0].AssignedEmail != "newemp.claude@nadiguamusang.com" {
		t.Fatalf("newemp panel accounts = %+v, want single auto-provisioned account", panel.Accounts)
	}
	if strings.Contains(accResp.Body, "alice+claude@singularity-x.ai") || strings.Contains(accResp.Body, "bob+claude@singularity-x.ai") {
		t.Fatalf("newemp leaked another employee's mailbox: %s", accResp.Body)
	}

	// 3. Existing employee Alice reuses her pre-existing managed account ssoTestAccountA (no duplicate).
	aliceToken := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
	aliceAccResp := h.request(http.MethodGet, "/api/claude-accounts", aliceToken, "")
	if aliceAccResp.Code != http.StatusOK {
		t.Fatalf("alice GET /api/claude-accounts = %d %s", aliceAccResp.Code, aliceAccResp.Body)
	}
	var alicePanel claudePanel
	if err := json.Unmarshal([]byte(aliceAccResp.Body), &alicePanel); err != nil {
		t.Fatalf("decode alice panel: %v", err)
	}
	if len(alicePanel.Accounts) != 1 || alicePanel.Accounts[0].ID != ssoTestAccountA || alicePanel.Accounts[0].AssignedEmail != "alice+claude@singularity-x.ai" {
		t.Fatalf("alice should reuse existing %s, got %+v", ssoTestAccountA, alicePanel.Accounts)
	}
	if strings.Contains(aliceAccResp.Body, "newemp.claude@nadiguamusang.com") {
		t.Fatalf("alice leaked newemp mailbox: %s", aliceAccResp.Body)
	}

	// 4. Admin disables newemp -> refresh immediately revokes access and returns 403 fail-closed.
	resolver.set("newemp@singularity-x.ai", mailBindingResolution{
		Activated: false,
		SSOEmail:  "newemp@singularity-x.ai",
		Reason:    "disabled",
	})
	revResp := h.request(http.MethodPost, "/api/sso/refresh-binding", newEmpToken, `{}`)
	if revResp.Code != http.StatusOK {
		t.Fatalf("refresh after disable = %d %s", revResp.Code, revResp.Body)
	}
	var revView ssoStatusView
	_ = json.Unmarshal([]byte(revResp.Body), &revView)
	if revView.ClaudeActivation == nil || revView.ClaudeActivation.Activated || revView.ClaudeActivation.Status != "disabled" {
		t.Fatalf("expected disabled status, got %+v", revView.ClaudeActivation)
	}
	if resp := h.request(http.MethodGet, "/api/claude-accounts", newEmpToken, ""); resp.Code != http.StatusForbidden {
		t.Fatalf("disabled employee /api/claude-accounts = %d, want 403", resp.Code)
	}
	if resp := h.request(http.MethodGet, "/api/mail", newEmpToken, ""); resp.Code != http.StatusForbidden {
		t.Fatalf("disabled employee /api/mail = %d, want 403", resp.Code)
	}

	// 5. Control plane unreachable -> fail closed with unreachable status and 403 (zero local fallback).
	resolver.setError(errors.New("tailcat down"))
	unreachResp := h.request(http.MethodPost, "/api/sso/refresh-binding", aliceToken, `{}`)
	if unreachResp.Code != http.StatusOK {
		t.Fatalf("refresh when unreachable = %d %s", unreachResp.Code, unreachResp.Body)
	}
	var unreachView ssoStatusView
	_ = json.Unmarshal([]byte(unreachResp.Body), &unreachView)
	if unreachView.ClaudeActivation == nil || unreachView.ClaudeActivation.Activated || unreachView.ClaudeActivation.Status != "unreachable" {
		t.Fatalf("expected unreachable status, got %+v", unreachView.ClaudeActivation)
	}
	// Bypass cache by ensuring cache wasn't populated on unreachable error, so /api/claude-accounts fails closed with 403.
	if resp := h.request(http.MethodGet, "/api/claude-accounts", aliceToken, ""); resp.Code != http.StatusForbidden {
		t.Fatalf("unreachable control plane /api/claude-accounts = %d, want 403", resp.Code)
	}
}

func TestSSOActivationBoundedGrace(t *testing.T) {
	const email = "alice@singularity-x.ai"
	for _, mode := range []string{"cold", "new-session", "recover", "limit", "disabled", "unbound", "revision", "mailbox", "unauthorized", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			h := newSSOHarness(t)
			c := h.server.mailCtl
			c.streamService = securityStream{}
			resolver := c.bindingResolver.(*fakeBindingResolver)
			service := h.server.ssoService()
			service.activations.pollInterval = time.Hour
			service.activations.cacheTTL = 0 // force every ordinary request through resolution
			if mode == "cold" {
				resolver.setError(errMailWatchUnavailable)
			}
			login := func() string { return h.loginAs("subject-alice", email, "Alice") }
			token := login()
			get := func(token string, want int) {
				t.Helper()
				if got := h.request("GET", "/api/claude-accounts", token, "").Code; got != want {
					t.Fatalf("accounts HTTP %d want %d", got, want)
				}
			}
			if mode == "cold" {
				get(token, 403)
				return
			}
			session, _ := service.sessions.get(token)
			old := session.binding
			stream := c.streams[ssoTestAccountA]
			if old == nil || stream == nil || stream.epoch != old {
				t.Fatal("missing active mail epoch")
			}
			switch mode {
			case "recover", "limit", "new-session":
				resolver.setError(errMailWatchUnavailable)
				if mode == "new-session" {
					other := service.sessions.create(ssoSession{Email: email, Subject: session.Subject, EmailVerified: true})
					get(other, 403)
				} else {
					get(token, 200)
				}
				if old.Err() != nil || stream.life.Err() != nil {
					t.Fatal("first outage canceled mail")
				}
				if mode != "limit" {
					resolver.setError(nil)
					get(token, 200)
					resolver.setError(context.DeadlineExceeded)
					get(token, 200)
					if old.Err() != nil || c.streams[ssoTestAccountA] != stream || stream.life.Err() != nil {
						t.Fatal("recovery did not reset failure count in place")
					}
					return
				}
			case "disabled", "unbound":
				resolver.set(email, mailBindingResolution{SSOEmail: email, Reason: mode})
			case "revision", "mailbox":
				res := mailBindingResolution{SSOEmail: email, ClaudeEmail: old.mailbox, Activated: true}
				if mode == "revision" {
					res.Epoch = "next"
				} else {
					res.ClaudeEmail = "new@example.com"
				}
				resolver.set(email, res)
			case "unauthorized":
				resolver.setError(errMailWatchUnauthorized)
			case "malformed":
				resolver.setError(errors.New("invalid response"))
			}
			if mode == "revision" || mode == "mailbox" {
				get(token, 200)
			} else {
				get(token, 403)
			}
			if old.Err() == nil || stream.life.Err() == nil {
				t.Fatal("old epoch survived rejection or replacement")
			}
			old.mu.RLock()
			defer old.mu.RUnlock()
			if old.grant != "" {
				t.Fatal("grant survived revocation")
			}
		})
	}
}

func TestSSOActivationLeaseStopsBlockedResolution(t *testing.T) {
	h := newSSOHarness(t)
	service := h.server.ssoService()
	service.activations.lease = 150 * time.Millisecond
	service.activations.pollInterval = time.Hour
	token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice")
	session, _ := service.sessions.get(token)
	entry, _ := service.activations.subjects.Load(session.Email)
	slot := entry.(*bindingSlot)
	// Simulate an unresponsive RPC holding the slot beyond its deadline.
	slot.Lock()
	defer slot.Unlock()
	select {
	case <-session.binding.Done():
		if time.Now().Before(slot.leaseEnd) || time.Since(slot.leaseEnd) > time.Second {
			t.Fatal("incorrect hard deadline")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lease blocked behind resolver lock")
	}
}

func TestMailBindingDenialBeforeTruncatedBody(t *testing.T) {
	for _, code := range []int{401, 403} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "30")
			w.WriteHeader(code)
		}))
		client := newMailWatchClient(mailWatchConfig{baseURL: server.URL})
		client.resolverKey = make([]byte, 32)
		_, err := client.ResolveBinding(t.Context(), "user@example.com")
		server.Close()
		if !errors.Is(err, errMailWatchUnauthorized) {
			t.Fatalf("HTTP %d misclassified", code)
		}
	}
}

type timeoutBindingResolver struct {
	mailBindingResolver
	stall atomic.Bool
}

func (r *timeoutBindingResolver) ResolveBinding(ctx context.Context, subject string) (mailBindingResolution, error) {
	if !r.stall.Load() {
		return r.mailBindingResolver.ResolveBinding(ctx, subject)
	}
	<-ctx.Done()
	return mailBindingResolution{}, ctx.Err()
}

func TestSSOActivationRPCTimeout(t *testing.T) {
	h := newSSOHarness(t)
	policy := h.server.ssoService().activations
	if policy.rpcTimeout != 8*time.Second || policy.cacheTTL != 6*time.Second || policy.pollInterval != 5*time.Second || policy.lease != 20*time.Second || policy.failureLimit != 2 {
		t.Fatal("unsafe production defaults")
	}
	policy.rpcTimeout = 25 * time.Millisecond
	policy.pollInterval = time.Hour
	r := &timeoutBindingResolver{mailBindingResolver: h.server.mailCtl.bindingResolver}
	h.server.mailCtl.bindingResolver = r
	token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice")
	before := h.status(token)
	r.stall.Store(true)
	refresh := func() {
		t.Helper()
		response := h.request("POST", "/api/sso/refresh-binding", token, "{}")
		var view ssoStatusView
		if response.Code != 200 || json.Unmarshal([]byte(response.Body), &view) != nil || view.ClaudeActivation == nil || !view.ClaudeActivation.Activated {
			t.Fatal("lost activation on one timeout")
		}
	}
	refresh()
	r.stall.Store(false)
	refresh()
	if after := h.status(token); after.ClaudeActivation.ClaudeEmail != before.ClaudeActivation.ClaudeEmail {
		t.Fatal("unexpected binding change")
	}
}
