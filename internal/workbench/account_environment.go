package workbench

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"golang.org/x/text/language"
)

// Canonical Zone records from the public-domain IANA tzdb (2026f).
//
//go:embed iana-zones.txt
var ianaZones string
var canonicalZone = func() map[string]string {
	names := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(ianaZones), "\n") {
		fields := strings.Fields(line)
		for _, name := range fields {
			names[name] = fields[0]
		}
	}
	names["UTC"] = "UTC"
	return names
}()
var zoneName = regexp.MustCompile(`^[A-Za-z0-9_+/-]+$`)

const accountLoopback = "127.0.0.1,localhost,::1"

// Connection details belong exclusively to the managed proxy store. ProxyNodeID
// on the account selects that existing route and is never a URL.
type accountEnvironment struct {
	Timezone     string `json:"timezone"`
	Language     string `json:"language"`
	RequireProxy bool   `json:"require_proxy"`
}

func (e accountEnvironment) validate(node string) error {
	if !zoneName.MatchString(e.Timezone) || canonicalZone[e.Timezone] != e.Timezone {
		return errors.New("invalid account timezone")
	}
	if _, err := time.LoadLocation(e.Timezone); err != nil {
		return errors.New("unknown account timezone")
	}
	tag, err := language.Parse(e.Language)
	if !accountLanguagePattern.MatchString(e.Language) || err != nil || tag.String() != e.Language || len(e.Language) > 63 {
		return errors.New("invalid account language")
	}
	if node != "" && !validClaudeID(node) || node == "" && e.RequireProxy {
		return errors.New("invalid account proxy selection")
	}
	return nil
}

func (s *Server) initialAccountEnvironment(node string) (*accountEnvironment, string, error) {
	data, err := os.ReadFile(filepath.Join(s.profile, "team-environment.json"))
	if err == nil {
		var policy teamEnvironment
		if json.Unmarshal(data, &policy) != nil || policy.validate(policy.ProxyNodeID) != nil {
			return nil, "", errors.New("invalid saved team environment")
		}
		if node == "" {
			node = policy.ProxyNodeID
		}
		return &policy.accountEnvironment, node, policy.validate(node)
	}
	if !os.IsNotExist(err) {
		return nil, "", errors.New("cannot read team environment")
	}
	get := func(key, fallback string) string {
		if v, ok := s.lookupEnv("CAGE_TEAM_" + key); ok {
			return v
		}
		return fallback
	}
	strict := get("REQUIRE_PROXY", "0")
	if strict != "0" && strict != "1" {
		return nil, "", errors.New("invalid team proxy requirement")
	}
	if node == "" {
		node = get("PROXY_NODE_ID", "")
	}
	// Preserve the VM and node region settings when no team override is supplied.
	cfg := cage.DefaultConfig()
	if saved, err := cage.Load(s.configPath); err == nil {
		cfg = saved
	}
	tz, lang := cfg.Timezone, cfg.BrowserLanguage
	if node != "" {
		prefs := Preferences{AutoTimezone: true, AutoLanguage: true}
		if data, err := os.ReadFile(filepath.Join(s.profile, "workbench.json")); err == nil {
			prefs.AutoLanguage = false
			_ = json.Unmarshal(data, &prefs)
		}
		nt, nl := accountRegionOverrides(s.profile, node, prefs)
		if nt != "" {
			tz = nt
		}
		if nl != "" {
			lang = nl
		}
	}
	// Older VM settings accepted IANA links and case-insensitive language tags.
	// Normalize inherited values once. Explicit policy input stays strict.
	if canonical := canonicalZone[tz]; canonical != "" {
		tz = canonical
	}
	if tag, err := language.Parse(lang); err == nil {
		lang = tag.String()
	}
	e := accountEnvironment{Timezone: get("TIMEZONE", tz), Language: get("LANGUAGE", lang), RequireProxy: strict == "1"}
	return &e, node, e.validate(node)
}

// Snapshot defaults on first admission, including an outstanding first login.
// Later edits to team settings affect only newly admitted accounts.
func (s *Server) pinAccountEnvironments(list *claudeAccountList) (bool, error) {
	changed := false
	pin := func(env **accountEnvironment, node *string) error {
		if *env != nil {
			return (*env).validate(*node)
		}
		e, n, err := s.initialAccountEnvironment(*node)
		if err == nil {
			*env, *node = e, n
			changed = true
		}
		return err
	}
	for i := range list.Accounts {
		a := &list.Accounts[i]
		if a.Source == "managed" || a.Source == "" {
			if err := pin(&a.Environment, &a.ProxyNodeID); err != nil {
				return false, err
			}
		}
	}
	if list.PendingDesktop != "" {
		if err := pin(&list.PendingDesktopEnvironment, &list.PendingDesktopProxyNode); err != nil {
			return false, err
		}
	} else {
		list.PendingDesktopEnvironment = nil
		list.PendingDesktopProxyNode = ""
	}
	if list.PendingLogin != "" {
		if err := pin(&list.PendingEnvironment, &list.PendingProxyNode); err != nil {
			return false, err
		}
	} else {
		list.PendingEnvironment = nil
	}
	return changed, nil
}

func (e accountEnvironment) locale() string {
	tag, _ := language.Parse(e.Language)
	base, _ := tag.Base()
	region, _ := tag.Region()
	return base.String() + "_" + region.String() + ".UTF-8"
}

func (e accountEnvironment) shellExports() string {
	// All values have passed validation on registry load.
	return fmt.Sprintf("unset HTTP_PROXY HTTPS_PROXY ALL_PROXY FTP_PROXY http_proxy https_proxy all_proxy ftp_proxy; "+
		"export TZ=%[1]s WORKBENCH_ACCOUNT_TIMEZONE=%[1]s "+
		"LANG=%[2]s LC_ALL=%[2]s WORKBENCH_ACCOUNT_LOCALE=%[2]s "+
		"BROWSER_LANG=%[3]s LANGUAGE=%[4]s NO_PROXY=%[5]s no_proxy=%[5]s; ",
		e.Timezone, e.locale(), e.Language, strings.ReplaceAll(e.Language, "-", "_"), accountLoopback)
}

type accountEnvironmentPatch struct {
	Timezone     *string `json:"timezone"`
	Language     *string `json:"language"`
	RequireProxy *bool   `json:"require_proxy"`
}

func (p accountEnvironmentPatch) apply(e accountEnvironment) accountEnvironment {
	if p.Timezone != nil {
		e.Timezone = *p.Timezone
	}
	if p.Language != nil {
		e.Language = *p.Language
	}
	if p.RequireProxy != nil {
		e.RequireProxy = *p.RequireProxy
	}
	return e
}

func (s *Server) updateAccountEnvironment(list *claudeAccountList, input claudeAccountInput) error {
	a := list.find(input.ID)
	if a == nil || a.Source != "managed" {
		return errors.New("environment requires a managed account")
	}
	next := input.Environment.apply(*a.Environment)
	node := a.ProxyNodeID
	if input.ProxyNodeID != nil {
		node = *input.ProxyNodeID
	}
	if err := next.validate(node); err != nil {
		return err
	}
	if next == *a.Environment {
		return nil
	}
	// A simultaneous route change performs this same idle check in setAccountNode.
	if node == a.ProxyNodeID {
		if err := s.checkAccountEnvironmentIdle(list, a); err != nil {
			return err
		}
	}
	a.Environment = &next
	return nil
}

type accountEnvironmentView struct {
	Timezone  string `json:"timezone"`
	Language  string `json:"language"`
	ProxyMode string `json:"proxy_mode"`
}

func (a claudeAccount) environmentView() *accountEnvironmentView {
	if a.Environment == nil {
		return nil
	}
	mode := "environment"
	if a.ProxyNodeID != "" {
		mode = "node"
	} else if a.DesktopDedicatedNetwork {
		mode = "dedicated"
	}
	return &accountEnvironmentView{a.Environment.Timezone, a.Environment.Language, mode}
}

func (s *Server) readAccountEnvironment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if e, scoped := scopedEmployee(r.Context()); scoped && !e.authorized(id) {
		employeeDenied(w)
		return
	}
	s.claudeAccounts.mu.Lock()
	defer s.claudeAccounts.mu.Unlock()
	list, err := s.loadClaudeAccounts()
	if err != nil {
		requestError(w, err)
		return
	}
	a := list.find(id)
	if a == nil || a.Source != "managed" {
		http.NotFound(w, r)
		return
	}
	jsonReply(w, a.environmentView())
}

type teamEnvironment struct {
	accountEnvironment
	ProxyNodeID string `json:"proxy_node_id"`
}

// Registered as an operator-only route in both directions. Replacing defaults
// never rewrites a pinned managed account or an outstanding login draft.
func (s *Server) teamEnvironmentPolicy(w http.ResponseWriter, r *http.Request) {
	s.op.Lock()
	defer s.op.Unlock()
	s.claudeAccounts.mu.Lock()
	defer s.claudeAccounts.mu.Unlock()
	if r.Method == http.MethodGet {
		env, node, err := s.initialAccountEnvironment("")
		if err != nil {
			requestError(w, err)
			return
		}
		jsonReply(w, teamEnvironment{*env, node})
		return
	}
	var next teamEnvironment
	if !readJSON(w, r, &next) {
		return
	}
	if err := next.validate(next.ProxyNodeID); err != nil {
		requestError(w, err)
		return
	}
	if next.ProxyNodeID != "" {
		if err := s.validateAccountNode(next.ProxyNodeID); err != nil {
			requestError(w, err)
			return
		}
	}
	if _, err := s.loadClaudeAccounts(); err != nil {
		requestError(w, err)
		return
	}
	if err := writePrivate(filepath.Join(s.profile, "team-environment.json"), next); err != nil {
		http.Error(w, "cannot save team environment", http.StatusInternalServerError)
		return
	}
	jsonReply(w, next)
}
