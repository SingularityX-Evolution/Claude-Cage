package workbench

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"al.essio.dev/pkg/shellescape"
	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
)

//go:embed linux-account-desktop.sh
var linuxAccountLauncher string

//go:embed desktop-isolation.sh
var desktopIsolation string

var linuxAccountDesktop = strings.Replace(linuxAccountLauncher, "# EMBED_DESKTOP_ISOLATION", desktopIsolation, 1)

type desktopEntry struct {
	Generation     int    `json:"generation,omitempty"`
	AssignedEmail  string `json:"assignedEmail,omitempty"`
	AccountID      string `json:"account_id,omitempty"`
	ID             string `json:"id"`
	Number         uint32 `json:"number"`
	Label          string `json:"label"`
	Running        bool   `json:"running"`
	Dedicated      bool   `json:"dedicated"`
	BrowserProfile bool   `json:"browser_profile,omitempty"`
	AccountBound   bool   `json:"account_bound,omitempty"`
	ProxyNodeID    string `json:"proxy_node_id,omitempty"`
	BrowserOnly    bool   `json:"browser_only,omitempty"`
}

// Assignment belongs to the authorized registry account, which need not
// share its ID with the desktop. Never infer it from a guest login.
func (s *Server) desktopForContext(ctx context.Context, entry desktopEntry) desktopEntry {
	entry.AssignedEmail = s.assignedMailboxForContext(ctx, entry.AccountID)
	return entry
}

func (s *Server) accountDesktopsSupported() bool {
	return !containerenv.Configured(s.profile)
}

func (s *Server) accountDesktop(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	browser := action == "browser" || action == "browser-ip" || action == "browser-claude"
	employee, scoped := scopedEmployee(r.Context())
	if !validClaudeID(id) || !(r.Method == "GET" && (action == "vnc" || action == "vnc-credentials" || action == "clipboard" || action == "input") || r.Method == "POST" && (action == "start" || action == "stop" || action == "resize" || browser)) {
		http.NotFound(w, r)
		return
	}
	var size displaySize
	var scale string
	if action == "resize" {
		var ok bool
		if size, scale, ok = readDisplaySize(w, r); !ok {
			return
		}
	} else if r.Method == "POST" {
		var input struct{}
		if !readJSON(w, r, &input) {
			return
		}
	}
	if !s.accountDesktopsSupported() {
		http.Error(w, "此环境尚未支持独立 Desktop", http.StatusNotImplemented)
		return
	}
	if !s.vmRunning() {
		http.Error(w, "请先启动环境", 409)
		return
	}
	s.claudeAccounts.mu.Lock()
	list, err := s.loadClaudeAccounts()
	s.claudeAccounts.mu.Unlock()
	if err != nil {
		requestError(w, err)
		return
	}
	if scoped && !employee.ownsDesktop(&list, id) {
		employeeDenied(w)
		return
	}
	if list.desktopOwner(id) == nil && list.PendingDesktop != id && (list.find(id) == nil || list.DesktopRedirects[id] != "") {
		http.NotFound(w, r)
		return
	}
	run := "/run/desktop-" + id
	if action == "input" || action == "clipboard" || action == "vnc" || action == "vnc-credentials" || action == "resize" {
		owner := list.controlOwner(id)
		if owner == nil {
			http.Error(w, errDesktopIsolation.Error(), http.StatusConflict)
			return
		}
		ctx, release, err := s.admitDesktop(r.Context(), id, owner)
		if err != nil {
			http.Error(w, errDesktopIsolation.Error(), http.StatusConflict)
			return
		}
		defer release()
		r = r.WithContext(ctx)
	}
	switch action {
	case "input":
		// The private HOME is chosen from the authorized instance, never from
		// input text. Its IBus socket is outside the service's private /tmp.
		s.streamDesktopCommand(w, r, `exec env HOME="$HOME/.local/share/desktop-profiles/`+id+`/home" /usr/local/libexec/native-input --relay`)
		return
	case "clipboard":
		s.sharedDesktopClipboard(w, r, id)
		return
	case "vnc":
		s.streamDesktopSocket(w, r, run+"/vnc.sock")
		return
	case "vnc-credentials":
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		// A session with a settings manager renders at the density its viewer
		// names. One started by an earlier version keeps 96 DPI: its viewer
		// sizes the display in CSS pixels.
		b, err := s.guest(ctx, desktopGuard(ctx)+"systemctl is-active --quiet desktop-"+id+".service && cat "+run+`/password && { if test -S "$HOME/.local/share/desktop-profiles/`+id+`/home/.cache/cage-input/input.sock"; then printf 1; else printf 0; fi; } && if test -f `+run+`/xsettings.pid; then printf ' %s' "$(cat `+run+`/base-display-scale 2>/dev/null)"; fi`)
		reply, ok := accountDesktopCredentials(b)
		if err != nil || !ok {
			http.Error(w, "此 Desktop 尚未启动", 409)
			return
		}
		permit, _ := ctx.Value(desktopPermitKey{}).(*desktopAttempt)
		if permit != nil && permit.link != nil {
			reply["isolation_verified"] = true
			if email := s.assignedMailboxForContext(ctx, permit.owner); email != "" {
				reply["assignedEmail"] = email
			}
		}
		// The attempt may have been superseded during SSH or mailbox lookup.
		// Its cancellation callback on ctx can still be waiting to run.
		if ctx.Err() != nil || (permit != nil && permit.life.Err() != nil) {
			http.Error(w, errDesktopIsolation.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		jsonReply(w, reply)
		return
	case "resize":
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		output, err := s.guestQuick(ctx, desktopGuard(ctx)+accountDesktopResizeScript(id, size.Width, size.Height, scale))
		if err != nil {
			http.Error(w, "Desktop 画面尺寸未能调整", 502)
			return
		}
		displayResizeReply(w, size, scale, output)
		return
	}
	var attempt *desktopAttempt
	scope := jobScope{admit: func() { attempt = s.desktopAccess.begin(id) }}
	if action != "stop" {
		scope.success = func() { s.desktopAccess.publish(attempt) }
	}
	if scoped {
		if employee.binding == nil || employee.lifetime == nil {
			employeeDenied(w)
			return
		}
		scope.session, scope.binding = employee.lifetime, employee.binding
	}
	job, err := s.submitScopedJob(requestInitiator(r), "desktop-instance-"+action, id, func() error {
		ctx := s.operationContext()
		if scoped && (employee.binding.refresh == nil || !employee.binding.refresh(ctx)) {
			return context.Canceled
		}
		// Reload inside the job's operation lock. A draft can be removed or
		// its dedicated-network selection can change between admission and execution.
		s.claudeAccounts.mu.Lock()
		current, err := s.loadClaudeAccounts()
		if err != nil {
			s.claudeAccounts.mu.Unlock()
			return err
		}
		if scoped && !employee.desktopAuthorized(&current, id) {
			s.claudeAccounts.mu.Unlock()
			return errors.New("Desktop 归属已变化，请刷新列表")
		}
		selected := current.desktopOwner(id)
		// Older callers can launch an existing account by its registry ID.
		if selected == nil && current.PendingDesktop != id && current.DesktopRedirects[id] == "" {
			if a := current.find(id); a != nil && a.DesktopInstanceID == "" && action == "start" {
				a.DesktopInstanceID = id
				err = s.saveClaudeAccounts(current)
				selected = a
			}
		}
		var owner claudeAccount
		if selected != nil {
			if browser && !selected.BrowserProfile && selected.ProxyNodeID != "" {
				if _, err = current.ensureBrowserProfile(selected.ID); err == nil {
					err = s.saveClaudeAccounts(current)
				}
			}
			owner = *selected
		} else if current.PendingDesktop == id {
			owner = claudeAccount{ID: id, Source: "managed", Environment: current.PendingDesktopEnvironment, ProxyNodeID: current.PendingDesktopProxyNode}
		}
		s.claudeAccounts.mu.Unlock()
		if err != nil {
			return err
		}
		if selected == nil && current.PendingDesktop != id {
			return errors.New("Desktop 归属已变化，请刷新列表")
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if action != "stop" && owner.Source == "managed" && owner.ProxyNodeID == "" {
			return errDesktopIsolation
		}
		if browser {
			page := ""
			if action == "browser-ip" {
				page = accountBrowserIPPage
			} else if action == "browser-claude" {
				page = accountBrowserClaudePage
			}
			return s.runDesktopAttempt(ctx, attempt, owner, "browser", &page)
		}
		return s.runDesktopAttempt(ctx, attempt, owner, action, nil)
	}, scope)
	jobReply(w, job, err)
}

// accountDesktopCredentials reads the password, whether native input is
// available and, for a session that follows its viewer, a space and the
// configured density.
func accountDesktopCredentials(b []byte) (map[string]any, bool) {
	if len(b) < 9 || (b[8] != '0' && b[8] != '1') || len(b) > 9 && b[9] != ' ' {
		return nil, false
	}
	dynamic, density := len(b) > 9, 1.0
	if dynamic {
		density = 2
		if strings.TrimSpace(string(b[10:])) == "1.5" {
			density = 1.5
		}
	}
	return map[string]any{"password": string(b[:8]), "native_input": b[8] == '1', "display_scale": density, "dynamic_scale": dynamic}, true
}

// The instance's X display is in its private /tmp and, with a dedicated
// network, in its own network namespace: the mode commands run in both, as
// the workspace user. id is a validated instance ID.
func accountDesktopResizeScript(id string, wid, hei int, scale string) string {
	run := "/run/desktop-" + id
	prelude := `pid=$(systemctl show --property=MainPID --value desktop-` + id + `.service)
test "${pid:-0}" -gt 1
display=$(cat ` + run + `/display)
case $display in ''|*[!0-9]*) exit 1 ;; esac
`
	enter := `sudo -n nsenter --target "$pid" --mount --net --setuid "$(id -u)" --setgid "$(id -g)" -- /usr/bin/env DISPLAY=":$display" XAUTHORITY=` + run + `/Xauthority /bin/bash -se`
	return displayResizeScript(run, prelude, "", enter, wid, hei, scale)
}

func (s *Server) changeAccountDesktop(parent context.Context, instance string, account claudeAccount, action string) error {
	return s.directDesktopAction(parent, instance, account, action, nil)
}

// Non-job launchers (mail, terminal, maintenance) hold the operation lock
// already. Keep the permit closed through the final browser navigation.
func (s *Server) directDesktopAction(ctx context.Context, id string, account claudeAccount, action string, page *string) error {
	// Admission may race another operation which already holds s.op.
	// Never let it overwrite a queued attempt for the same instance.
	s.jobs.mu.Lock()
	if job := s.jobs.state; job.Running && job.Target == id && strings.HasPrefix(job.Kind, "desktop-instance-") {
		s.jobs.mu.Unlock()
		return errJobBusy
	}
	attempt := s.desktopAccess.begin(id)
	s.jobs.mu.Unlock()
	if err := s.runDesktopAttempt(ctx, attempt, account, action, page); err != nil {
		return err
	}
	if action == "start" || action == "browser" {
		s.desktopAccess.publish(attempt)
	}
	return nil
}

func (s *Server) runDesktopAttempt(ctx context.Context, attempt *desktopAttempt, account claudeAccount, action string, page *string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := s.executeDesktopAction(ctx, attempt.id, account, action); err != nil {
		return err
	}
	if action != "start" && action != "browser" {
		return ctx.Err()
	}
	if requiresDesktopIsolation(&account) {
		attempt.owner, attempt.node, attempt.persistent = account.ID, account.ProxyNodeID, account.BrowserProfile
		attempt.link = s.desktopLink(account.ID, account.ProxyNodeID)
		gen, err := s.attestDesktop(ctx, attempt)
		if err != nil {
			return err
		}
		attempt.generation = gen
	}
	if page != nil {
		if attempt.link == nil || !attempt.persistent {
			return errDesktopIsolation
		}
		if err := s.sendAccountBrowser(context.WithValue(ctx, desktopPermitKey{}, attempt), account, *page); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *Server) executeDesktopAction(parent context.Context, instance string, account claudeAccount, action string) error {
	if action == "start" || action == "browser" {
		if err := s.resolveAccountEnvironment(&account, false); err != nil {
			return err
		}
	}
	if (action == "start" || action == "browser") && (account.Source == "managed" || account.BrowserProfile || account.Environment != nil && account.Environment.RequireProxy) {
		if account.ProxyNodeID == "" && (!account.DesktopDedicatedNetwork || account.BrowserProfile) {
			return errors.New("账号需要独立代理网络")
		}
		if account.BoundMailbox != "" {
			if err := s.validateEmployeeEnvironment(&account); err != nil {
				return err
			}
		}
	}
	if s.desktopAction != nil {
		return s.desktopAction(parent, instance, account, action)
	}
	var err error
	scope := "stop"
	if action == "delete" {
		scope = "delete"
	}
	starting := action == "start" || action == "browser"
	var key []byte
	if starting {
		scope = "shared"
		if account.DesktopDedicatedNetwork {
			scope = "dedicated"
		}
		if account.ProxyNodeID != "" {
			if err = s.prepareRoute(parent, account, true); err != nil {
				return err
			}
			if account.BrowserProfile && (account.Environment == nil || !account.Environment.RequireProxy) {
				if err = s.checkAccountBrowserNode(parent, account.ProxyNodeID); err != nil {
					return err
				}
			}
			scope = "node-" + account.ID
		}
		key, err = s.account.desktopKey()
		if err != nil {
			return err
		}
		defer clear(key)
		support := cage.DesktopFileSupportScript() + cage.AccountBrowserSupportScript()
		if err = s.runDesktopScript("set -euo pipefail\n"+support, 20*time.Second); err != nil {
			return err
		}
	}
	code := account.guestID()
	if code == "" {
		code = "default"
	}
	if starting && action != "browser" && validClaudeID(instance) && s.hostToolsServing() {
		prep := fmt.Sprintf("umask 077\nmkdir -p \"$HOME/.local/share/desktop-profiles/%s/data\"", instance)
		if code == "default" {
			prep += fmt.Sprintf(" \"$HOME/.local/share/desktop-profiles/%s/code\"", instance)
		}
		if prepErr := s.runDesktopScript("set -euo pipefail\n"+prep+"\n", 15*time.Second); prepErr == nil {
			s.syncHostToolsConfigNow(parent)
		}
	}
	ctx, cancel := context.WithTimeout(parent, 100*time.Second)
	defer cancel()
	envPrefix := ""
	if starting && (account.Environment != nil || account.ProxyNodeID != "") {
		tz, lang := "", ""
		if e := account.Environment; e != nil {
			tz, lang = e.Timezone, e.Language
			envPrefix += "CAGE_ACCOUNT_LOCALE=" + shellescape.Quote(e.locale()) + " "
		} else {
			tz, lang = s.accountRegionOverrides(account.ProxyNodeID)
		}
		if tz != "" {
			envPrefix += "CAGE_ACCOUNT_TZ=" + shellescape.Quote(tz) + " "
		}
		if lang != "" {
			envPrefix += "CAGE_ACCOUNT_LANGUAGE=" + shellescape.Quote(lang) + " "
		}
	}
	profile := "legacy"
	if account.BrowserProfile {
		profile = "persistent"
	}
	relay := 0
	if starting && account.ProxyNodeID != "" {
		link := s.desktopLink(account.ID, account.ProxyNodeID)
		if link == nil {
			return errDesktopIsolation
		}
		relay = link.pid
	}
	command := fmt.Sprintf("exec env %s/bin/bash -c %s -- %s %s %s %s %s %d", envPrefix, shellescape.Quote(linuxAccountDesktop), instance, code, scope, profile, action, relay)
	cmd := s.sshCommand(ctx, "-T", s.sshTarget(), "--", command)
	cmd.Stdin = bytes.NewReader(key)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if action == "delete" {
			return errors.New("无法清理客机内的 Desktop 实例数据，暂未删除记录，请重试")
		}
		msg := "Desktop 操作失败，请确认已安装 Claude Desktop 并检查客机服务"
		if action == "browser" {
			msg = "账号浏览器未能打开，请检查 Chromium 和账号出口。"
		}
		if bytes.Contains(output, []byte("专属网络尚未就绪")) {
			msg = "此账号的专属网络尚未就绪"
		}
		return errors.New(msg)
	}
	if action == "start" {
		s.watchDesktopLogins()
	}
	return nil
}
