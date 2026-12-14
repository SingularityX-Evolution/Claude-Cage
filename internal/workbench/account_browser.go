package workbench

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
)

const (
	accountBrowserOpener     = "/usr/local/lib/desktop-auth-browser.py"
	accountBrowserIPPage     = "https://api.ip.sb/ip"
	accountBrowserClaudePage = "https://claude.ai/login"
)

var errAccountBrowserIdentity = errors.New("登录身份与账号浏览器不匹配，请使用对应账号重新授权。")

func (s *Server) newAccountBrowser(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AccountID string `json:"account_id"`
		Label     string `json:"label"`
		Node      string `json:"proxy_node_id"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if employee, scoped := scopedEmployee(r.Context()); scoped && (!employee.authorized(input.AccountID) || input.Node != "") {
		employeeDenied(w)
		return
	}
	if !s.accountDesktopsSupported() {
		http.Error(w, "此环境尚未支持账号浏览器", http.StatusNotImplemented)
		return
	}
	if !s.op.TryLock() {
		http.Error(w, "环境正在处理其他操作，请稍后重试", http.StatusConflict)
		return
	}
	defer s.op.Unlock()
	m := &s.claudeAccounts
	m.mu.Lock()
	defer m.mu.Unlock()
	list, err := s.loadClaudeAccounts()
	if err == nil {
		var id string
		id, err = s.configureAccountBrowser(r.Context(), &list, input.AccountID, input.Label, input.Node)
		if err == nil {
			err = s.saveClaudeAccounts(list)
		}
		if err == nil {
			jsonReply(w, list.desktopEntry(id))
			return
		}
	}
	requestError(w, err)
}

func (s *Server) configureAccountBrowser(ctx context.Context, list *claudeAccountList, accountID, label, node string) (string, error) {
	if accountID == "" {
		label = strings.TrimSpace(label)
		if !validClaudeLabel(label) {
			return "", errors.New("请填写账号浏览器名称，最多 64 个字符，不能含控制字符")
		}
		if node != "" {
			if err := s.validateAccountNode(node); err != nil {
				return "", err
			}
		}
		accountID = randomToken()[:24]
		if list.find(accountID) != nil || list.PendingLogin == accountID {
			return "", errors.New("账号浏览器标识冲突，请重试")
		}
		a := claudeAccount{ID: accountID, Source: "managed", Status: "signed_out", Label: label, ProxyNodeID: node}
		if err := s.resolveAccountEnvironment(&a, true); err != nil {
			return "", err
		}
		list.Accounts = append(list.Accounts, a)
	}
	a := list.find(accountID)
	if a == nil || a.Source != "managed" || a.DesktopInstanceID == "default" || a.DesktopDedicatedNetwork {
		return "", errors.New("请使用独立账号和账号出口创建浏览器")
	}
	if a.BrowserProfile {
		return a.DesktopInstanceID, nil
	}
	if s.claudeLoginActive(a.ID) {
		return "", errors.New("请先结束该账号的登录，再启用账号浏览器")
	}
	entry, err := list.createDesktop(a.ID)
	if err != nil {
		return "", err
	}
	if s.vmRunning() {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		state, err := s.guest(ctx, "systemctl show --property=ActiveState --value desktop-"+entry.ID+".service")
		if err != nil {
			return "", errors.New("无法确认账号窗口状态，暂未启用账号浏览器")
		}
		switch strings.TrimSpace(string(state)) {
		case "inactive", "failed":
		default:
			return "", errors.New("请先关闭该账号的 Desktop，再启用账号浏览器")
		}
	}
	a.BrowserProfile = true
	return entry.ID, nil
}

// Check the node before opening an account window, using the egress gate's
// existing policy. The browser itself still runs inside the selected scope.
func (s *Server) checkAccountBrowserNode(parent context.Context, node string) error {
	ctx, cancel := context.WithTimeout(parent, 24*time.Second)
	defer cancel()
	gate, err := cage.OpenGateClient(s.instanceDir())
	if err == nil {
		err = gate.CheckAccountNode(ctx, node)
	}
	if err != nil {
		return errors.New("账号出口不可用，请检查节点或确认切换出口。")
	}
	return nil
}

// Start the registered profile and send the address under the same operation
// lock used to change its route or delete it.
func (s *Server) openAccountBrowserPage(ctx context.Context, a claudeAccount, address string) error {
	if a.ProxyNodeID == "" {
		return errors.New("账号浏览器需要独立代理网络")
	}
	if !a.BrowserProfile {
		return errors.New("此账号没有独立浏览器配置")
	}
	if err := s.changeAccountDesktop(ctx, a.DesktopInstanceID, a, "browser"); err != nil {
		return err
	}
	return s.sendAccountBrowser(ctx, a, address)
}

// Send the URL on stdin so SSH command arguments and sudo logs do not carry
// official authorization links. The guest opens it in the account display.
func (s *Server) sendAccountBrowser(parent context.Context, a claudeAccount, address string) error {
	if !a.BrowserProfile || !validClaudeID(a.DesktopInstanceID) {
		return errors.New("账号浏览器配置无效")
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	command := "exec " + accountBrowserOpener + " --account-id " + a.DesktopInstanceID + " --stdin"
	cmd := s.sshCommand(ctx, "-T", s.sshTarget(), "--", command)
	cmd.Stdin = strings.NewReader(address)
	if err := cmd.Run(); err != nil {
		return errors.New("账号浏览器未能打开页面，请确认配置已打开。")
	}
	return nil
}
