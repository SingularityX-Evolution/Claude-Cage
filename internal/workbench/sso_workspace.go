package workbench

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
)

var errSSOMigrationRequired = errors.New("请由管理员解锁原有工作区以完成迁移")

// A standalone registration cannot claim an existing SSO-only workspace.
func (a *localAccount) checkStandaloneCreation() error {
	_, err := os.Lstat(filepath.Join(filepath.Dir(a.path), "sso-workspace.key"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errors.New("工作区已使用 SSO，请恢复 SSO 配置后登录")
}

func workspaceBinding(r *accountRecord, key []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("Cage workspace binding v1"))
	mac.Write(r.Salt)
	mac.Write(r.Nonce)
	mac.Write(r.SealedKey)
	return mac.Sum(nil)
}

// The controller owns the profile lock. CreatePrivateFile publishes a complete
// key without replacing an existing one, including during offline migration.
func readSSOWorkspaceKey(path string) ([]byte, error) {
	if err := host.CheckPrivateFile(path); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() != 32 || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		return nil, errors.New("SSO 工作区密钥的长度或文件权限无效")
	}
	key, err := os.ReadFile(path)
	if err == nil && len(key) != 32 {
		clear(key)
		return nil, errors.New("SSO 工作区密钥长度无效")
	}
	return key, err
}

func (a *localAccount) loadSSOWorkspaceKey(path string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ssoKeyReady && len(a.key) == 32 {
		return false, nil
	}
	key, err := readSSOWorkspaceKey(path)
	if errors.Is(err, os.ErrNotExist) {
		candidate := a.key
		if len(candidate) == 0 {
			if a.record != nil {
				return false, errSSOMigrationRequired
			}
			candidate = make([]byte, 32)
			defer clear(candidate)
			if _, err := rand.Read(candidate); err != nil {
				return false, err
			}
		}
		if len(candidate) != 32 {
			return false, errors.New("工作区密钥长度无效")
		}
		if err := host.CreatePrivateFile(path, candidate); err != nil && !errors.Is(err, os.ErrExist) {
			return false, err
		}
		key, err = readSSOWorkspaceKey(path)
	}
	if err != nil {
		return false, err
	}
	if len(a.key) > 0 && !bytes.Equal(a.key, key) {
		clear(key)
		return false, errors.New("SSO 工作区密钥与已解锁的账户不匹配")
	}
	if a.record != nil {
		want := workspaceBinding(a.record, key)
		if len(a.record.WorkspaceBinding) == 0 {
			if len(a.key) == 0 {
				clear(key)
				return false, errSSOMigrationRequired
			}
			record := *a.record
			record.WorkspaceBinding = want
			if err := writePrivate(a.path, &record); err != nil {
				clear(key)
				return false, errors.New("无法保存工作区密钥绑定")
			}
			a.record = &record
		} else if !hmac.Equal(want, a.record.WorkspaceBinding) {
			clear(key)
			return false, errors.New("SSO 工作区密钥与本地账户不匹配，请从同一份备份恢复")
		}
	}
	changed := len(a.key) == 0 || a.trustedSession
	if changed {
		a.setKey(key)
	} else {
		clear(key)
	}
	a.ssoKeyReady = true
	return changed, nil
}

func (s *Server) ensureSSOAccountUnlocked() error {
	s.ssoAccountMu.Lock()
	defer s.ssoAccountMu.Unlock()
	return s.unlockSSOWorkspace()
}

func (s *Server) unlockSSOWorkspace() error {
	changed, err := s.account.loadSSOWorkspaceKey(filepath.Join(s.profile, "sso-workspace.key"))
	if changed {
		s.refreshShellLoginWatch()
		s.restartPluginsAfterUnlock()
	}
	return err
}
