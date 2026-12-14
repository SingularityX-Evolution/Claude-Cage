package workbench

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/Lee-xeo/Claude-Cage/internal/managedproxy"
)

func TestAccountEnvironmentValidation(t *testing.T) {
	for _, bad := range []string{"", "Local", "Etc/Unknown", "/etc/localtime", "../UTC", "UTC\n", "Etc//UTC", "UTC;false", "Unknown/Place"} {
		if (accountEnvironment{Timezone: bad, Language: "en-US"}).validate("") == nil {
			t.Errorf("accepted timezone %q", bad)
		}
	}
	for _, bad := range []string{"", "en_US.UTF-8", "en-us", "en-US,en", "en-US\n", " --lang", "--remote-debugging-port", "en;sh", "en-XYZXYZXYZ"} {
		if (accountEnvironment{Timezone: "UTC", Language: bad}).validate("") == nil {
			t.Errorf("accepted language %q", bad)
		}
	}
	e := accountEnvironment{Timezone: "Etc/GMT+3", Language: "zh-Hant-TW", RequireProxy: true}
	for _, bad := range []string{"", "file:///tmp/config", "https://invalid.example/subscription", "socks5://user:password@invalid.example:1", "--proxy-server", "../node"} {
		if err := e.validate(bad); err == nil || bad != "" && strings.Contains(err.Error(), bad) {
			t.Fatalf("unsafe node rejection")
		}
	}
	if err := e.validate(strings.Repeat("c", 24)); err != nil {
		t.Fatal(err)
	}
}

func TestAccountEnvironmentPinAndConcurrentLaunch(t *testing.T) {
	s := testServer(t)
	node := strings.Repeat("c", 24)
	t.Setenv("CAGE_TEAM_PROXY_NODE_ID", node)
	t.Setenv("CAGE_TEAM_REQUIRE_PROXY", "1")
	t.Setenv("CAGE_TEAM_TIMEZONE", "Asia/Tokyo")
	t.Setenv("CAGE_TEAM_LANGUAGE", "ja-JP")
	list := claudeAccountList{}
	aID, err := s.configureAccountBrowser(t.Context(), &list, "", "A", "")
	if err != nil {
		t.Fatal(err)
	}
	bID, err := s.configureAccountBrowser(t.Context(), &list, "", "B", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAGE_TEAM_LANGUAGE", "de-DE")
	restarted := &Server{profile: s.profile}
	list, err = restarted.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if a := list.find(aID); a.Environment.Language != "ja-JP" || a.ProxyNodeID != node || !a.Environment.RequireProxy {
		t.Fatal("existing account drifted")
	}
	if cmd, err := s.routeAccountCommand(t.Context(), aID, "true"); err == nil || cmd != "" {
		t.Fatal("unreachable required node admitted")
	}
	// Both accounts must fail closed when their distinct nodes are unavailable.
	list.find(bID).ProxyNodeID = strings.Repeat("d", 24)
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{aID, bID} {
		if cmd, err := s.routeAccountCommand(t.Context(), id, "true"); err == nil || cmd != "" {
			t.Fatal("unavailable node admitted")
		}
	}

	if runtime.GOOS == "windows" {
		t.Skip("guest shell payload requires a POSIX shell")
	}
	// Launch child processes for both profiles simultaneously with a stub
	// payload in place of the official login binary. Each reads its own env.
	list.find(aID).ProxyNodeID = ""
	list.find(aID).Environment.RequireProxy = false
	list.find(bID).ProxyNodeID = ""
	list.find(bID).Environment = &accountEnvironment{Timezone: "Europe/Paris", Language: "fr-FR"}
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"TZ", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "BROWSER_LANG"} {
		t.Setenv(key, "parent")
	}
	var wg sync.WaitGroup
	for _, account := range list.Accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			script, err := s.routeAccountCommand(t.Context(), account.ID, `printf '%s|%s|%s|%s|%s|%s' "$LOGIN_OWNER" "$TZ" "$BROWSER_LANG" "$LANG" "$NO_PROXY" "${HTTPS_PROXY:-}"`)
			if err != nil {
				t.Error(err)
				return
			}
			got, err := exec.Command("sh", "-c", script).Output()
			want := strings.Join([]string{account.ID, account.Environment.Timezone, account.Environment.Language, account.Environment.locale(), accountLoopback, ""}, "|")
			if err != nil || string(got) != want {
				t.Errorf("child environment mismatch for %s", account.ID)
			}
		}()
	}
	wg.Wait()
	for _, key := range []string{"TZ", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "BROWSER_LANG"} {
		if os.Getenv(key) != "parent" {
			t.Errorf("parent %s changed", key)
		}
	}
}

func TestSSOAccountEnvironmentGateway(t *testing.T) {
	for _, role := range []string{"employee", "admin", "local"} {
		t.Run(role, func(t *testing.T) {
			h := newSSOHarness(t)
			list, err := h.server.loadClaudeAccounts()
			if err != nil {
				t.Fatal(err)
			}
			store, err := managedproxy.Load(h.server.profile)
			if err != nil {
				t.Fatal(err)
			}
			a := list.find(ssoTestAccountA)
			a.ProxyNodeID = store.Selected
			a.Environment = &accountEnvironment{Timezone: "UTC", Language: "en-US", RequireProxy: true}
			if err := h.server.saveClaudeAccounts(list); err != nil {
				t.Fatal(err)
			}
			if role == "admin" {
				data, err := os.ReadFile(h.identity)
				if err != nil {
					t.Fatal(err)
				}
				var mapping mailIdentityFile
				if err := json.Unmarshal(data, &mapping); err != nil {
					t.Fatal(err)
				}
				mapping.Employees[0].Role = "admin"
				h.env["CAGE_SSO_ADMIN_SUBJECT"] = "subject-alice"
				if err := writePrivate(h.identity, mapping); err != nil {
					t.Fatal(err)
				}
			}
			token := ""
			if role == "local" {
				h.env["CAGE_SSO_ENABLED"] = "0"
			} else {
				token, err = h.loginWithMutate()
				if err != nil {
					t.Fatal(err)
				}
			}
			get := func(id string) *ssoResponse {
				return h.request("GET", "/api/claude-accounts/"+id+"/environment", token, "")
			}
			got := get(a.ID)
			var summary map[string]string
			if got.Code != 200 || json.Unmarshal([]byte(got.Body), &summary) != nil || !reflect.DeepEqual(summary, map[string]string{"timezone": a.Environment.Timezone, "language": a.Environment.Language, "proxy_mode": "node"}) {
				t.Fatalf("unexpected summary (HTTP %d)", got.Code)
			}
			mutate := func(id, fields string) *ssoResponse {
				return h.request("POST", "/api/claude-accounts", token, `{"action":"update","id":"`+id+`",`+fields+`}`)
			}
			team := `{"timezone":"Asia/Tokyo","language":"ja-JP","require_proxy":false,"proxy_node_id":""}`
			teamPost := h.request("POST", "/api/team-environment", token, team)
			if role == "employee" {
				if teamPost.Code != 403 || h.request("GET", "/api/team-environment", token, "").Code != 403 {
					t.Fatal("employee accessed team defaults")
				}
			} else {
				if teamPost.Code != 200 {
					t.Fatalf("update team defaults: %d", teamPost.Code)
				}
				env, node, err := h.server.initialAccountEnvironment("")
				if err != nil || env.Language != "ja-JP" || node != "" {
					t.Fatal("team update did not apply")
				}
				if got := get(a.ID); !strings.Contains(got.Body, a.Environment.Language) {
					t.Fatal("team update changed existing account")
				}
			}
			fields := `"environment":{"language":"fr-CA"}`
			if role != "local" {
				if get(ssoTestAccountB).Code != 403 || mutate(a.ID, fields).Code != 403 || mutate(ssoTestAccountB, fields).Code != 403 {
					t.Fatal("failed employee scope")
				}
				panel := h.request("GET", "/api/claude-accounts", token, "")
				if panel.Code != 200 || strings.Contains(panel.Body, store.Selected) || strings.Contains(panel.Body, store.Auth) || strings.Contains(panel.Body, "require_proxy") {
					t.Fatal("employee panel exposed proxy configuration")
				}
				return
			}
			if get(ssoTestAccountB).Code != 200 || mutate(a.ID, fields).Code != 200 || !strings.Contains(get(a.ID).Body, "fr-CA") {
				t.Fatal("operator update failed")
			}
			if mutate(a.ID, `"proxy_node_id":""`).Code == 200 {
				t.Fatal("accepted direct fallback")
			}
		})
	}
}

// Launch the guest's real browser opener with a stand-in executable. Both
// account-bound displays share one Unix home in this fixture, as restored
// default desktops can. Cookies and language preferences must still be separate.
func TestAccountEnvironmentBrowserProcesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest launch requires a POSIX shell")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	home := t.TempDir()
	bin := t.TempDir()
	if err = os.WriteFile(filepath.Join(bin, "chromium"), []byte("#!/bin/sh\nprintf '%s\\n' \"$TZ\" \"$NO_PROXY\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s := testServer(t)
	list := claudeAccountList{Accounts: []claudeAccount{
		{ID: strings.Repeat("a", 24), Source: "managed", Environment: &accountEnvironment{Timezone: "Asia/Tokyo", Language: "ja-JP"}},
		{ID: strings.Repeat("b", 24), Source: "managed", Environment: &accountEnvironment{Timezone: "Europe/Paris", Language: "fr-FR"}},
	}}
	if err = s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list.Accounts {
		t.Run(a.ID, func(t *testing.T) {
			t.Parallel()
			run := t.TempDir()
			if err := os.WriteFile(filepath.Join(run, "account-scope"), []byte(a.ID+" shared"), 0600); err != nil {
				t.Fatal(err)
			}
			script, err := s.routeAccountCommand(t.Context(), a.ID, `exec "$PYTHON" -I ../cage/desktop-auth-browser.py https://example.invalid/`)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = []string{"PYTHON=" + python, "PATH=" + bin + ":/usr/bin:/bin", "HOME=" + home, "XDG_RUNTIME_DIR=" + run}
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			profile := filepath.Join(home, ".local/share/workbench/default-desktop-browsers", a.ID)
			for _, arg := range []string{a.Environment.Timezone, accountLoopback, "--lang=" + a.Environment.Language, "--user-data-dir=" + profile} {
				if !strings.Contains("\n"+string(out), "\n"+arg+"\n") {
					t.Fatalf("missing browser argument or environment value %q", arg)
				}
			}
			data, err := os.ReadFile(filepath.Join(profile, "Default", "Preferences"))
			if err != nil {
				t.Fatal(err)
			}
			var prefs struct {
				Intl struct {
					Languages string `json:"accept_languages"`
				} `json:"intl"`
			}
			if err := json.Unmarshal(data, &prefs); err != nil || prefs.Intl.Languages != a.Environment.Language+","+strings.Split(a.Environment.Language, "-")[0] {
				t.Fatal("wrong Accept-Language preferences")
			}
		})
	}
}

func TestAccountEnvironmentLegacyReadAndDedicatedNetwork(t *testing.T) {
	s := testServer(t)
	id := strings.Repeat("c", 24)
	legacy := claudeAccount{ID: id, Source: "managed", DesktopDedicatedNetwork: true}
	if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{legacy}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.profile, "claude-accounts.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAGE_TEAM_PROXY_NODE_ID", strings.Repeat("a", 24))
	t.Setenv("CAGE_TEAM_TIMEZONE", "Europe/Stockholm")
	resolved, err := s.accountForRoute(id)
	if err != nil || resolved.Environment.Timezone != "Europe/Stockholm" || resolved.ProxyNodeID != "" || !resolved.DesktopDedicatedNetwork {
		t.Fatal("legacy route or named zone changed", err)
	}
	t.Setenv("CAGE_TEAM_LANGUAGE", "--invalid")
	for _, brokenFile := range []bool{false, true} {
		if brokenFile {
			if err := os.WriteFile(filepath.Join(s.profile, "team-environment.json"), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		list, err := s.loadClaudeAccounts()
		if err != nil || list.find(id).Environment != nil || list.find(id).ProxyNodeID != "" {
			t.Fatal("registry read depends on team configuration")
		}
		if panel := request(s, "GET", "/api/claude-accounts", s.origin, "", true); panel.Code != 200 {
			t.Fatalf("catalog HTTP %d", panel.Code)
		}
		if _, err := s.accountForRoute(id); err == nil {
			t.Fatal("launch accepted broken team configuration")
		}
	}
	current, err := os.ReadFile(path)
	if err != nil || string(current) != string(original) {
		t.Fatal("read modified registry")
	}
}

func TestAccountEnvironmentZoneLinksAndLocale(t *testing.T) {
	s := testServer(t)
	for _, tz := range []string{"Europe/Amsterdam", "Europe/Stockholm", "Asia/Kuala_Lumpur", "Africa/Addis_Ababa", "Atlantic/Reykjavik", "US/Pacific"} {
		t.Setenv("CAGE_TEAM_TIMEZONE", tz)
		e, _, err := s.initialAccountEnvironment("")
		if err != nil || e.Timezone != tz {
			t.Fatalf("zone %s: %v", tz, err)
		}
	}
	for _, lang := range []string{"es-419", "en-001"} {
		e := accountEnvironment{Timezone: "UTC", Language: lang}
		if e.validate("") != nil || e.locale() != "en_US.UTF-8" || !strings.Contains(e.shellExports(), "BROWSER_LANG="+lang) {
			t.Fatalf("invalid locale handling for %s", lang)
		}
	}
}

func TestAccountEnvironmentDraftNodeRegion(t *testing.T) {
	s := testServer(t)
	store, err := managedproxy.Load(s.profile)
	if err != nil {
		t.Fatal(err)
	}
	node := store.Selected
	id := strings.Repeat("c", 24)
	dir := filepath.Join(managedproxy.Dir(s.profile), "account-policy")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, node+".location.json"), []byte(`{"country_code":"SE","timezone":"Europe/Stockholm"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.saveClaudeAccounts(claudeAccountList{Accounts: []claudeAccount{}, PendingLogin: id, PendingEnvironment: &accountEnvironment{Timezone: "UTC", Language: "en-US"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.setLoginDraftNode(id, node); err != nil {
		t.Fatal(err)
	}
	list, err := s.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if e := list.PendingEnvironment; e.Timezone != "Europe/Stockholm" || e.Language != "sv-SE" || list.PendingProxyNode != node {
		t.Fatal("draft kept stale region")
	}
}

func TestAccountEnvironmentLegacyBrowserDraftPromotion(t *testing.T) {
	s := testServer(t)
	t.Setenv("CAGE_TEAM_TIMEZONE", "UTC")
	t.Setenv("CAGE_TEAM_PROXY_NODE_ID", strings.Repeat("b", 24))
	id := strings.Repeat("a", 24)
	list := claudeAccountList{Accounts: []claudeAccount{{ID: id, Source: "managed", DesktopInstanceID: id, BrowserProfile: true}}}
	identity := claudeGuestSnapshot{LoggedIn: true, Email: "account@example.invalid", Organization: "example"}
	changed, _, restart, err := s.bindDesktopLogin(&list, id, identity)
	if err != nil || !changed || !restart {
		t.Fatalf("legacy draft promotion: changed=%v restart=%v err=%v", changed, restart, err)
	}
	a := list.find(id)
	if a.browserDraft() || a.Environment == nil || a.Environment.Timezone != "UTC" || a.ProxyNodeID != "" {
		t.Fatal("legacy draft promotion must pin the environment and preserve the route")
	}
}

func TestAccountEnvironmentTeamProxyInheritance(t *testing.T) {
	for _, source := range []string{"environment", "file"} {
		t.Run(source, func(t *testing.T) {
			s := testServer(t)
			node := strings.Repeat("c", 24)
			team := teamEnvironment{accountEnvironment{Timezone: "UTC", Language: "en-US", RequireProxy: true}, node}
			if source == "file" {
				if err := writePrivate(filepath.Join(s.profile, "team-environment.json"), team); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("CAGE_TEAM_PROXY_NODE_ID", node)
				t.Setenv("CAGE_TEAM_REQUIRE_PROXY", "1")
				t.Setenv("CAGE_TEAM_TIMEZONE", team.Timezone)
				t.Setenv("CAGE_TEAM_LANGUAGE", team.Language)
			}

			legacy := []claudeAccount{
				{ID: strings.Repeat("a", 24), Source: "managed"},
				{ID: strings.Repeat("b", 24), Source: "managed", DesktopDedicatedNetwork: true},
			}
			if err := s.saveClaudeAccounts(claudeAccountList{Accounts: legacy}); err != nil {
				t.Fatal(err)
			}
			// Stub the guest observation; keep the same route lookup as a real refresh.
			s.claudeAccounts.probe = func(_ context.Context, id string) (claudeGuestSnapshot, error) {
				_, err := s.boundGuestAccount(id, "")
				return claudeGuestSnapshot{}, err
			}
			for _, a := range legacy {
				wantMode := "environment"
				if a.DesktopDedicatedNetwork {
					wantMode = "dedicated"
				}
				t.Run(wantMode, func(t *testing.T) {
					resp := request(s, "GET", "/api/claude-accounts/"+a.ID+"/environment", s.origin, "", true)
					var summary accountEnvironmentView
					if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &summary) != nil || summary != (accountEnvironmentView{team.Timezone, team.Language, wantMode}) {
						t.Fatalf("unexpected environment summary: %d %+v", resp.Code, summary)
					}
					if cmd, err := s.routeAccountCommand(t.Context(), a.ID, "true"); err != nil || cmd == "" {
						t.Fatalf("legacy route unavailable: %v", err)
					}
					call := s.claudeAccounts.claim(a.ID)
					s.runClaudeRefresh(t.Context(), a.ID, a.ID, call, false)
					if call.err != nil {
						t.Fatal(call.err)
					}
					list, err := s.loadClaudeAccounts()
					if err != nil {
						t.Fatal(err)
					}
					saved := list.find(a.ID)
					if saved == nil || saved.CheckedAt == 0 || saved.Environment != nil || saved.ProxyNodeID != "" || saved.DesktopDedicatedNetwork != a.DesktopDedicatedNetwork {
						t.Fatal("refresh did not preserve legacy route and environment")
					}
				})
			}

			draft, err := s.selectClaudeAccount("", true, "")
			if err != nil {
				t.Fatal(err)
			}
			list, err := s.loadClaudeAccounts()
			if err != nil {
				t.Fatal(err)
			}
			newID, err := s.configureAccountBrowser(t.Context(), &list, "", "New", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.saveClaudeAccounts(list); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{draft.ID, newID} {
				account, err := s.accountForRoute(id)
				if err != nil || account.Environment == nil || !account.Environment.RequireProxy || account.ProxyNodeID != node {
					t.Fatalf("admission failed to pin required team route: %v", err)
				}
				if cmd, err := s.routeAccountCommand(t.Context(), id, "true"); err == nil || cmd != "" {
					t.Fatal("unavailable required proxy allowed a launch")
				}
			}
		})
	}
}
