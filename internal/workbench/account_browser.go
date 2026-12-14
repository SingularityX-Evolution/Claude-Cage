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
	if a := list.find(accountID); a != nil && !a.BrowserProfile && a.BoundMailbox == "" && s.claudeLoginActive(a.ID) {
		return "", errors.New("请先结束该账号的登录，再启用账号浏览器")
	}
	return list.ensureBrowserProfile(accountID)
}

// The caller owns the operation lock. Re-read after admission to avoid
// writing a stale account over a concurrent binding or desktop update.
func (s *Server) employeeBrowserAccount(employee ssoSession, id string) (claudeAccount, error) {
	s.claudeAccounts.mu.Lock()
	defer s.claudeAccounts.mu.Unlock()
	list, err := s.loadClaudeAccounts()
	if err != nil {
		return claudeAccount{}, err
	}
	a := list.find(id)
	if a == nil || !employee.authorized(id) || a.ProxyNodeID == "" || !sameMailbox(a.BoundMailbox, employee.mailbox(id)) ||
		(a.Email != "" && !sameMailbox(a.Email, a.BoundMailbox)) || a.Status == "changed" || a.Status == "duplicate" {
		return claudeAccount{}, errAccountBrowserIdentity
	}
	if err := s.validateEmployeeEnvironment(a); err != nil {
		return claudeAccount{}, err
	}
	if !a.BrowserProfile {
		if _, err := list.ensureBrowserProfile(id); err != nil {
			return claudeAccount{}, err
		}
		if err := s.saveClaudeAccounts(list); err != nil {
			return claudeAccount{}, err
		}
	}
	return *a, nil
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
