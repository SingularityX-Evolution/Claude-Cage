package workbench

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func coldSSOWorkspace(t *testing.T, admin bool) *ssoHarness {
	t.Helper()
	h := newSSOHarness(t)
	a, err := loadLocalAccount(h.server.profile)
	if err != nil {
		t.Fatal(err)
	}
	h.server.account = a
	if admin {
		var mapping mailIdentityFile
		data, err := os.ReadFile(h.identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &mapping); err != nil {
			t.Fatal(err)
		}
		mapping.Employees[0].Role = "admin"
		h.env["CAGE_SSO_ADMIN_SUBJECT"] = "subject-alice"
		if err := writePrivate(h.identity, mapping); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func checkSSOKeyAfterRestart(t *testing.T, s *Server, want []byte) {
	t.Helper()
	info, err := os.Stat(filepath.Join(s.profile, "sso-workspace.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 32 || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatal("wrong persisted key size or permissions")
	}
	a, err := loadLocalAccount(s.profile)
	if err != nil {
		t.Fatal(err)
	}
	restarted := &Server{profile: s.profile, account: a, envLookup: s.envLookup}
	if err := restarted.ensureSSOAccountUnlocked(); err != nil {
		t.Fatal(err)
	}
	got, err := a.desktopKey()
	if err != nil || !bytes.Equal(want, got) {
		t.Fatal("desktop key changed across restart")
	}
}

func TestSSOColdWorkspace(t *testing.T) {
	for _, role := range []string{"employee", "admin"} {
		t.Run(role, func(t *testing.T) {
			h := coldSSOWorkspace(t, role == "admin")
			token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
			if h.status(token).Employee.IsAdmin != (role == "admin") {
				t.Fatal("wrong role")
			}
			for _, path := range []string{"/api/mail", "/api/claude-accounts", "/api/account"} {
				resp := h.request("GET", path, token, "")
				if resp.Code != 200 {
					t.Fatalf("%s: %d", path, resp.Code)
				}
				if path == "/api/account" {
					var v accountView
					if json.Unmarshal([]byte(resp.Body), &v) != nil || !v.SSOManaged || !v.Exists || !v.Unlocked || v.Username != "Alice Chen" || v.Email != "alice@singularity-x.ai" {
						t.Fatal("missing authenticated workspace view")
					}
				}
			}
			key, err := h.server.account.desktopKey()
			if err != nil {
				t.Fatal(err)
			}
			checkSSOKeyAfterRestart(t, h.server, key)
		})
	}
}

func TestSSOLegacyWorkspaceMigration(t *testing.T) {
	for _, action := range []string{"unlock", "recovery-reset"} {
		t.Run(action, func(t *testing.T) {
			h := coldSSOWorkspace(t, true)
			password := "original fixture password"
			a := h.server.account
			code, err := a.createAccount("Original", password, "")
			if err != nil {
				t.Fatal(err)
			}
			key, err := a.desktopKey()
			if err != nil {
				t.Fatal(err)
			}
			a.lock()
			token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
			if h.request("GET", "/api/mail", token, "").Code != 423 {
				t.Fatal("legacy workspace opened before migration")
			}
			if _, err := os.Stat(filepath.Join(h.server.profile, "sso-workspace.key")); !os.IsNotExist(err) {
				t.Fatal("legacy key replaced before migration")
			}
			body := map[string]string{"password": password}
			if action == "recovery-reset" {
				password = "new fixture password"
				body = map[string]string{"password": password, "confirm_password": password, "recovery_key": code}
			}
			payload, _ := json.Marshal(body)
			if resp := h.request("POST", "/api/account/"+action, token, string(payload)); resp.Code != 200 {
				t.Fatalf("migration returned %d", resp.Code)
			}
			for _, op := range []string{"lock", "suspend", "unlock", "logout", "create", "profile", "password", "recovery-reset", "recovery-generate", "device-enroll", "device-revoke", "device-unlock"} {
				if resp := h.request("POST", "/api/account/"+op, token, "{}"); resp.Code != 409 {
					t.Fatalf("%s returned %d", op, resp.Code)
				}
			}
			checkSSOKeyAfterRestart(t, h.server, key)
			standalone := testServer(t)
			standalone.profile = h.server.profile
			standalone.account, err = loadLocalAccount(standalone.profile)
			if err != nil {
				t.Fatal(err)
			}
			if resp := request(standalone, "GET", "/api/account", "", "", true); resp.Code != 200 || !bytes.Contains(resp.Body.Bytes(), []byte(`"unlocked":false`)) {
				t.Fatal("standalone accepted managed key")
			}
			if err := standalone.account.unlock(password); err != nil {
				t.Fatal(err)
			}
			got, err := standalone.account.desktopKey()
			if err != nil || !bytes.Equal(got, key) {
				t.Fatal("standalone password no longer opens original key")
			}
		})
	}
}

func TestSSOCorruptWorkspaceKey(t *testing.T) {
	h := coldSSOWorkspace(t, true)
	path := filepath.Join(h.server.profile, "sso-workspace.key")
	if err := os.WriteFile(path, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice Chen")
	if resp := h.request("GET", "/api/account", token, ""); resp.Code != 503 {
		t.Fatal("invalid workspace key accepted")
	}
	if _, ok := h.server.account.access(); ok {
		t.Fatal("invalid file unlocked workspace")
	}
}

func TestSSOStandaloneModeSwitch(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "sso-workspace.key")
	a, err := loadLocalAccount(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.loadSSOWorkspaceKey(path); err != nil {
		t.Fatal(err)
	}
	standalone, err := loadLocalAccount(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := standalone.createAccount("local", "example-password", ""); err == nil {
		t.Fatal("standalone registration claimed SSO-only workspace")
	}
	if err := standalone.trustedLogin("create", "", t.TempDir()); err == nil {
		t.Fatal("trusted registration claimed SSO-only workspace")
	}
	if _, err = standalone.loadSSOWorkspaceKey(path); err != nil || !bytes.Equal(a.key, standalone.key) {
		t.Fatal("SSO key lost across mode changes")
	}
}

func TestSSORejectsSplitKeyAndUnconfirmedLegacyRecord(t *testing.T) {
	d := t.TempDir()
	a, err := loadLocalAccount(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.create("local", "example-password", ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d, "sso-workspace.key")
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	a.lock()
	if _, err := a.loadSSOWorkspaceKey(path); err == nil || len(a.key) > 0 {
		t.Fatal("unrelated key unlocked the account")
	}
	a.record.WorkspaceBinding = nil
	if _, err := a.loadSSOWorkspaceKey(path); err != errSSOMigrationRequired {
		t.Fatal("legacy key accepted without confirmation")
	}
	if err := a.unlock("example-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.loadSSOWorkspaceKey(path); err == nil {
		t.Fatal("unrelated key accepted after password verification")
	}
}
