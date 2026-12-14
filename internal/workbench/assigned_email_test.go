package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAssignedEmailUnloggedAccountAndRBACIsolation(t *testing.T) {
	h := newSSOHarness(t)
	// Ensure both accounts are NOT logged in (empty Email, signed_out status).
	h.server.claudeAccounts.mu.Lock()
	list, err := h.server.loadClaudeAccounts()
	if err != nil {
		h.server.claudeAccounts.mu.Unlock()
		t.Fatalf("loadClaudeAccounts: %v", err)
	}
	for i := range list.Accounts {
		list.Accounts[i].Email = ""
		list.Accounts[i].Status = "signed_out"
		list.Accounts[i].CodeUnlinked = true
	}
	if err := h.server.saveClaudeAccounts(list); err != nil {
		h.server.claudeAccounts.mu.Unlock()
		t.Fatalf("saveClaudeAccounts: %v", err)
	}
	h.server.claudeAccounts.mu.Unlock()

	aliceToken := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
	bobToken := h.loginAs("subject-bob", "bob@singularity-x.ai", "Bob Li")

	readAccounts := func(token string) []claudePanelAccount {
		t.Helper()
		resp := h.request(http.MethodGet, "/api/claude-accounts", token, "")
		if resp.Code != http.StatusOK {
			t.Fatalf("GET /api/claude-accounts status = %d, want 200 (body=%s)", resp.Code, resp.Body)
		}
		var panel claudePanel
		if err := json.Unmarshal([]byte(resp.Body), &panel); err != nil {
			t.Fatalf("decode panel: %v", err)
		}
		return panel.Accounts
	}

	aliceAccounts := readAccounts(aliceToken)
	if len(aliceAccounts) != 1 || aliceAccounts[0].ID != ssoTestAccountA {
		t.Fatalf("alice visible accounts = %+v, want only %s", aliceAccounts, ssoTestAccountA)
	}
	if aliceAccounts[0].Email != "" {
		t.Fatalf("expected unlogged account email empty, got %q", aliceAccounts[0].Email)
	}
	if aliceAccounts[0].AssignedEmail != "alice+claude@singularity-x.ai" {
		t.Fatalf("alice assignedEmail = %q, want alice+claude@singularity-x.ai", aliceAccounts[0].AssignedEmail)
	}

	bobAccounts := readAccounts(bobToken)
	if len(bobAccounts) != 1 || bobAccounts[0].ID != ssoTestAccountB {
		t.Fatalf("bob visible accounts = %+v, want only %s", bobAccounts, ssoTestAccountB)
	}
	if bobAccounts[0].AssignedEmail != "bob+claude@singularity-x.ai" {
		t.Fatalf("bob assignedEmail = %q, want bob+claude@singularity-x.ai", bobAccounts[0].AssignedEmail)
	}

	// Verify browserStateForHostContext enforces strict per-employee RBAC isolation.
	h.server.rememberLoginTab("tab-alice", ssoTestAccountA)
	h.server.rememberLoginTab("tab-bob", ssoTestAccountB)
	snapshot := []byte(`{"active":"tab-alice","tabs":[{"id":"tab-alice","kind":"web","login":true,"incognito":true},{"id":"tab-bob","kind":"web","login":true,"incognito":true},{"id":"tab-generic","kind":"web","login":true,"incognito":true}]}`)

	aliceSession, ok := h.server.ssoService().sessions.get(aliceToken)
	if !ok {
		t.Fatal("missing fixture session")
	}
	aliceSession, activation := h.server.syncSessionWithActivation(t.Context(), aliceToken, aliceSession, false)
	if !activation.Activated {
		t.Fatal("missing activation")
	}
	aliceCtx := context.WithValue(context.Background(), ssoEmployeeKey{}, aliceSession)
	mapped, err := h.server.browserStateForHostContext(aliceCtx, snapshot)
	if err != nil {
		t.Fatalf("browserStateForHostContext(alice): %v", err)
	}
	if strings.Contains(string(mapped), "bob+claude@singularity-x.ai") {
		t.Fatalf("alice browser state leaked bob's mailbox: %s", string(mapped))
	}
	var parsed struct {
		Tabs []struct {
			ID            string `json:"id"`
			AccountID     string `json:"accountId"`
			AssignedEmail string `json:"assignedEmail"`
		} `json:"tabs"`
	}
	if err := json.Unmarshal(mapped, &parsed); err != nil {
		t.Fatalf("unmarshal mapped state: %v", err)
	}
	byID := map[string]struct {
		accountID string
		email     string
	}{}
	for _, tab := range parsed.Tabs {
		byID[tab.ID] = struct {
			accountID string
			email     string
		}{tab.AccountID, tab.AssignedEmail}
	}
	if byID["tab-alice"].email != "alice+claude@singularity-x.ai" || byID["tab-alice"].accountID != ssoTestAccountA {
		t.Fatalf("tab-alice = %+v, want alice assignedEmail", byID["tab-alice"])
	}
	if byID["tab-bob"].email != "" || byID["tab-bob"].accountID != "" {
		t.Fatalf("tab-bob leaked to alice: %+v", byID["tab-bob"])
	}
	if byID["tab-generic"].email != "alice+claude@singularity-x.ai" {
		t.Fatalf("tab-generic fallback for sole authorized mailbox = %+v, want alice", byID["tab-generic"])
	}

	// Verify disabled test account hides assignedEmail in realtime mode.
	h.server.mailCtl.realtime = true
	h.server.mailCtl.testEntry = false
	if got := h.server.assignedMailboxForContext(aliceCtx, ssoTestAccountA); got != "" {
		t.Fatalf("disabled realtime test account leaked assignedEmail %q", got)
	}
}

func TestAssignedEmailDesktopIsolationBeforeLogin(t *testing.T) {
	h := newSSOHarness(t)
	list, err := h.server.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	const instance = "abcdefabcdefabcdefabcdef"
	a := list.find(ssoTestAccountA)
	a.DesktopInstanceID, a.Email, a.Status = instance, "", "signed_out"
	if err := h.server.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	const subject = "alice@singularity-x.ai"
	const own = "alice+claude@singularity-x.ai"
	const foreign = "bob+claude@singularity-x.ai"
	alice := h.loginAs("subject-alice", subject, "Alice")
	bob := h.loginAs("subject-bob", "bob@singularity-x.ai", "Bob")
	for _, path := range []string{"/api/desktops", "/api/desktop-instances"} {
		res := h.request("GET", path, alice, "")
		var catalog struct{ Accounts, Instances []desktopEntry }
		if res.Code != 200 || json.Unmarshal([]byte(res.Body), &catalog) != nil || len(catalog.Instances) != 1 || len(catalog.Accounts) != 1 ||
			catalog.Instances[0].ID != instance || catalog.Instances[0].AssignedEmail != own || catalog.Accounts[0].AssignedEmail != own || strings.Contains(res.Body, foreign) {
			t.Fatal("incorrect desktop assignment")
		}
		if other := h.request("GET", path, bob, ""); other.Code != 200 || strings.Contains(other.Body, own) || !strings.Contains(other.Body, foreign) {
			t.Fatal("cross-employee catalog")
		}
	}
	for _, path := range []string{"/api/claude-account-browsers", "/api/desktop-instances", "/api/desktop-instances/" + instance + "/metadata"} {
		body := `{"account_id":"` + ssoTestAccountA + `"}`
		if strings.HasSuffix(path, "/metadata") {
			body = `{"label":"Pilot"}`
		}
		res := h.request("POST", path, alice, body)
		var entry desktopEntry
		if res.Code != 200 || json.Unmarshal([]byte(res.Body), &entry) != nil || entry.ID != instance || entry.AssignedEmail != own {
			t.Fatalf("missing assignment on %s: %d", path, res.Code)
		}
		if other := h.request("POST", path, bob, body); other.Code != 403 || strings.Contains(other.Body, own) {
			t.Fatal("foreign mutation leaked assignment")
		}
	}
	h.server.mailCtl.bindingResolver.(*fakeBindingResolver).set(subject, mailBindingResolution{SSOEmail: subject, Reason: "disabled"})
	if h.request("POST", "/api/sso/refresh-binding", alice, "{}").Code != 200 {
		t.Fatal("revocation failed")
	}
	if res := h.request("GET", "/api/desktop-instances", alice, ""); res.Code != 403 || strings.Contains(res.Body, own) || strings.Contains(res.Body, foreign) {
		t.Fatal("inactive employee saw assignment")
	}
}
