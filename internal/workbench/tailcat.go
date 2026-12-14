package workbench

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
)

// Private names are interpreted strictly by the host controller, never by OS
// DNS, /etc/hosts, TUN, a host proxy, or the Debian guest VM.
const (
	mailTailcatName  = "mailwatch.mini.tailcat"
	clashTailcatName = "clashsub.mini.tailcat"

	tailcatMailRemotePort  = "18746"
	tailcatClashRemotePort = "18444"

	tailcatDeviceKeyFile   = "tailcat-device.private.json"
	tailcatGatewayAddrFile = "tailcat-gateway.addr"
)

var (
	tailcatPeer       = regexp.MustCompile(`^tc[A-Za-z0-9_-]{16,}$`)
	tailcatName       = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+tailcat$`)
	tailcatForwardRow = regexp.MustCompile(`127\.0\.0\.1:(\d+)\s*->\s*remote\s+localhost:(\d+)`)

	errTailcatKeyBusy = errors.New("Tailcat key is already in use by another process")
)

type tailcatDialer func(context.Context, string, string) (net.Conn, error)

type tailcatLockLease struct {
	PID       int               `json:"pid"`
	PeerHash  string            `json:"peerHash"`
	Ports     map[string]string `json:"ports"`
	UpdatedAt int64             `json:"updatedAt"`
}

type privateServices struct {
	mail, clash, key, address, bin, profile string
	life                                    context.Context
	manager                                 *tailcatManager
	dial                                    tailcatDialer
}

func (s *Server) privateServices() privateServices {
	get := func(key, fallback string) string {
		if value, ok := s.lookupEnv(key); ok {
			trimmed := strings.ToLower(strings.TrimSpace(value))
			if trimmed != "" {
				return trimmed
			}
		}
		return fallback
	}
	key, _ := s.lookupEnv("CAGE_TAILCAT_KEY_FILE")
	address, _ := s.lookupEnv("CAGE_TAILCAT_ADDRESS_FILE")
	bin, _ := s.lookupEnv("CAGE_TAILCAT_BIN")
	addrPath := strings.TrimSpace(address)
	if addrPath == "" && s.profile != "" {
		candidate := filepath.Join(s.profile, tailcatGatewayAddrFile)
		if info, err := os.Lstat(candidate); err == nil && info.Mode().IsRegular() {
			addrPath = candidate
		}
	}
	return privateServices{
		mail:    get("CAGE_TAILCAT_MAIL_HOST", mailTailcatName),
		clash:   get("CAGE_TAILCAT_CLASH_HOST", clashTailcatName),
		key:     strings.TrimSpace(key),
		address: addrPath,
		bin:     strings.TrimSpace(bin),
		profile: s.profile,
		life:    s.lifetimeContext(),
		manager: s.tailcatManager(),
		dial:    s.tailcatDial,
	}
}

func (s *Server) tailcatManager() *tailcatManager {
	s.tailcatMu.Lock()
	defer s.tailcatMu.Unlock()
	if s.tailcatMgr == nil {
		s.tailcatMgr = &tailcatManager{}
	}
	return s.tailcatMgr
}

func (s *Server) closeTailcat() {
	s.tailcatMu.Lock()
	mgr := s.tailcatMgr
	s.tailcatMu.Unlock()
	if mgr != nil {
		mgr.close()
	}
}

func isPrivateServiceName(host string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".tailcat")
}

func (p privateServices) endpoint(u *url.URL, name string) bool {
	return u != nil && tailcatName.MatchString(name) && name != "" && p.mail != p.clash &&
		strings.EqualFold(u.Hostname(), name) && u.Port() == "" && u.Scheme == "http" &&
		u.User == nil && u.Fragment == ""
}

func validatePrivateTailcatFile(path string) error {
	if path == "" || !filepath.IsAbs(path) || host.CheckPrivateFile(path) != nil {
		return errors.New("Tailcat requires a private key and peer address file")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 8192 || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		return errors.New("invalid Tailcat file size or permissions")
	}
	return nil
}

func (p privateServices) validateCredentials() (string, error) {
	_, peer, err := p.resolveCredentials()
	return peer, err
}

func (p privateServices) resolveCredentials() (string, string, error) {
	if err := validatePrivateTailcatFile(p.address); err != nil {
		return "", "", err
	}
	raw, err := os.ReadFile(p.address)
	peer := strings.TrimSpace(string(raw))
	if err != nil || len(peer) > 4096 || !tailcatPeer.MatchString(peer) {
		return "", "", errors.New("invalid private Tailcat peer address")
	}
	if p.key != "" {
		if err := validatePrivateTailcatFile(p.key); err != nil {
			return "", "", err
		}
		return p.key, peer, nil
	}
	if p.profile == "" || !filepath.IsAbs(p.profile) {
		return "", "", errors.New("Tailcat requires a private key or profile directory")
	}
	deviceKeyPath := filepath.Join(p.profile, tailcatDeviceKeyFile)
	if err := ensureTailcatDeviceKey(p.bin, deviceKeyPath); err != nil {
		return "", "", err
	}
	return deviceKeyPath, peer, nil
}

// ensureTailcatDeviceKey validates an existing per-device client key or
// generates a fresh 0600 WireGuard key inside the profile directory so each
// device/profile uses a unique nodekey and never shares an operator SSH key.
func ensureTailcatDeviceKey(binOverride, keyPath string) error {
	if keyPath == "" || !filepath.IsAbs(keyPath) {
		return errors.New("invalid Tailcat device key path")
	}
	if _, err := os.Lstat(keyPath); err == nil {
		return validatePrivateTailcatFile(keyPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("unable to inspect Tailcat device key")
	}
	dir := filepath.Dir(keyPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("unable to prepare Tailcat key directory")
	}
	lockFile, err := openTailcatLockFile(keyPath)
	if err != nil {
		return err
	}
	defer lockFile.Close()

	// Wait briefly if another goroutine/process is generating the same profile key.
	deadline := time.Now().Add(5 * time.Second)
	locked := false
	for {
		lockErr := lockController(lockFile)
		if lockErr == nil {
			locked = true
			break
		}
		if !controllerLockContended(lockErr) {
			return errors.New("unable to lock Tailcat device key")
		}
		if _, statErr := os.Lstat(keyPath); statErr == nil {
			return validatePrivateTailcatFile(keyPath)
		}
		if time.Now().After(deadline) {
			return errTailcatKeyBusy
		}
		time.Sleep(50 * time.Millisecond)
	}
	if locked {
		defer func() { _ = unlockController(lockFile) }()
	}

	// Re-check after acquiring the exclusive lock.
	if _, err := os.Lstat(keyPath); err == nil {
		return validatePrivateTailcatFile(keyPath)
	}

	executable, err := resolveTailcatBinary(binOverride)
	if err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".tailcat-gen-%d-%d.private.json", os.Getpid(), time.Now().UnixNano()))
	defer os.Remove(tmpPath)

	genCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(genCtx, executable, "genkey", "--client", "--key="+tmpPath)
	cmd.Env = tailcatCleanEnv(executable)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return errors.New("Tailcat failed to generate device key")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			return errors.New("unable to secure Tailcat device key")
		}
	}
	if err := validatePrivateTailcatFile(tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, keyPath); err != nil {
		return errors.New("unable to persist Tailcat device key")
	}
	return validatePrivateTailcatFile(keyPath)
}

func tailcatCleanEnv(executable string) []string {
	env := []string{"PATH=" + filepath.Dir(executable)}
	if home, herr := os.UserHomeDir(); herr == nil {
		env = append(env, "HOME="+home)
	}
	return env
}

func hashTailcatPeer(peer string) string {
	sum := sha256.Sum256([]byte(peer))
	return hex.EncodeToString(sum[:])
}

func openTailcatLockFile(keyPath string) (*os.File, error) {
	lockPath := keyPath + ".lock"
	if info, err := os.Lstat(lockPath); err == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.New("invalid Tailcat lock file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("unable to inspect Tailcat lock file")
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("unable to open Tailcat lock file")
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(lockPath, 0o600)
	}
	return f, nil
}

func readTailcatLockLease(f *os.File) (tailcatLockLease, bool) {
	if f == nil {
		return tailcatLockLease{}, false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return tailcatLockLease{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil || len(raw) == 0 {
		return tailcatLockLease{}, false
	}
	var lease tailcatLockLease
	if err := json.Unmarshal(raw, &lease); err != nil {
		return tailcatLockLease{}, false
	}
	if lease.PID <= 0 || lease.PeerHash == "" || len(lease.Ports) == 0 {
		return tailcatLockLease{}, false
	}
	return lease, true
}

func writeTailcatLockLease(f *os.File, peer string, ports map[string]string) {
	if f == nil {
		return
	}
	copied := make(map[string]string, len(ports))
	for k, v := range ports {
		copied[k] = v
	}
	payload, err := json.Marshal(tailcatLockLease{
		PID:       os.Getpid(),
		PeerHash:  hashTailcatPeer(peer),
		Ports:     copied,
		UpdatedAt: time.Now().UnixMilli(),
	})
	if err != nil {
		return
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, io.SeekStart)
	_, _ = f.Write(payload)
	_ = f.Sync()
}

func releaseTailcatLock(f *os.File) {
	if f == nil {
		return
	}
	_ = f.Truncate(0)
	_ = unlockController(f)
	_ = f.Close()
}

func isLoopbackHostPort(addr string) bool {
	h, portStr, err := net.SplitHostPort(addr)
	if err != nil || h != "127.0.0.1" {
		return false
	}
	p, err := strconv.Atoi(portStr)
	return err == nil && p > 0 && p <= 65535
}

func probeTailcatLocalPort(ctx context.Context, addr string) bool {
	if !isLoopbackHostPort(addr) {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(probeCtx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// acquireTailcatLock acquires an exclusive flock on <keyPath>.lock so no two
// tailcat forward processes can ever run concurrently with the same WireGuard
// private key. If another live forwarder already holds the lock for the exact
// same peer and exposes a healthy local listener for remotePort, its active
// loopback address is returned for safe reuse without spawning a second child.
func acquireTailcatLock(ctx context.Context, keyPath, peer, remotePort string) (*os.File, string, error) {
	targetHash := hashTailcatPeer(peer)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		f, err := openTailcatLockFile(keyPath)
		if err != nil {
			return nil, "", err
		}
		lockErr := lockController(f)
		if lockErr == nil {
			return f, "", nil
		}
		if !controllerLockContended(lockErr) {
			_ = f.Close()
			return nil, "", errors.New("unable to lock Tailcat private key")
		}
		lease, hasLease := readTailcatLockLease(f)
		_ = f.Close()

		if hasLease {
			if lease.PeerHash != targetHash {
				return nil, "", errTailcatKeyBusy
			}
			if processExists(lease.PID) {
				if addr := lease.Ports[remotePort]; probeTailcatLocalPort(ctx, addr) {
					return nil, addr, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, "", errTailcatKeyBusy
		}
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (p privateServices) transport(name, remotePort string) *http.Transport {
	return &http.Transport{
		// Private .tailcat routes MUST never consult HTTP_PROXY / HTTPS_PROXY / ALL_PROXY.
		Proxy:                 nil,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			h, portNumber, err := net.SplitHostPort(address)
			if err != nil || !strings.EqualFold(h, name) || portNumber != "80" || !tailcatName.MatchString(name) || p.mail == p.clash {
				return nil, errors.New("invalid private service address")
			}
			if err = ctx.Err(); err != nil {
				return nil, err
			}
			if p.dial != nil {
				return p.dial(ctx, name, remotePort)
			}
			keyPath, peer, err := p.resolveCredentials()
			if err != nil {
				return nil, err
			}
			if p.manager == nil {
				return nil, errors.New("Tailcat manager unavailable")
			}
			localAddr, err := p.manager.ensurePort(ctx, p.life, p.bin, keyPath, peer, remotePort)
			if err != nil {
				return nil, err
			}
			var dialer net.Dialer
			conn, dialErr := dialer.DialContext(ctx, "tcp", localAddr)
			if dialErr != nil {
				// Forwarder may have exited between health checks; reset and retry once.
				p.manager.invalidate(localAddr)
				localAddr, err = p.manager.ensurePort(ctx, p.life, p.bin, keyPath, peer, remotePort)
				if err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, "tcp", localAddr)
			}
			return conn, nil
		},
	}
}

// tailcatManager owns a single host-only userspace `tailcat forward` child
// process for the controller lifetime, protected by an exclusive <key>.lock
// file lock so one WireGuard private key is never used by two concurrent
// tailcat processes on the same host.
type tailcatManager struct {
	mu       sync.Mutex
	key      string
	peer     string
	ports    map[string]string // remotePort -> "127.0.0.1:<ephemeralPort>"
	cancel   context.CancelFunc
	done     chan struct{}
	lockFile *os.File
	backoff  time.Time
}

func resolveTailcatBinary(override string) (string, error) {
	if override != "" {
		if _, err := os.Stat(override); err != nil {
			return "", errors.New("Tailcat executable unavailable")
		}
		return override, nil
	}
	if executable, err := exec.LookPath("tailcat"); err == nil {
		return executable, nil
	}
	if runtime.GOOS == "darwin" {
		const brewPath = "/opt/homebrew/bin/tailcat"
		if _, err := os.Stat(brewPath); err == nil {
			return brewPath, nil
		}
	}
	return "", errors.New("Tailcat executable unavailable")
}

func (m *tailcatManager) ensurePort(ctx, life context.Context, binOverride, key, peer, remotePort string) (string, error) {
	m.mu.Lock()
	if m.done != nil {
		select {
		case <-m.done:
			lf := m.lockFile
			m.ports = nil
			m.done = nil
			m.cancel = nil
			m.lockFile = nil
			m.mu.Unlock()
			releaseTailcatLock(lf)
			m.mu.Lock()
		default:
			if m.key == key && m.peer == peer {
				if addr, ok := m.ports[remotePort]; ok {
					m.mu.Unlock()
					return addr, nil
				}
			} else {
				// Credentials or peer changed: recycle the old forwarder.
				m.stopLocked()
			}
		}
	}
	if life != nil && life.Err() != nil {
		m.mu.Unlock()
		return "", errors.New("controller shutting down")
	}
	if !m.backoff.IsZero() && time.Now().Before(m.backoff) {
		m.mu.Unlock()
		return "", errors.New("Tailcat forwarder cooling down after failure")
	}
	m.mu.Unlock()

	executable, err := resolveTailcatBinary(binOverride)
	if err != nil {
		return "", err
	}

	lockFile, reusedAddr, err := acquireTailcatLock(ctx, key, peer, remotePort)
	if err != nil {
		return "", err
	}
	if reusedAddr != "" {
		return reusedAddr, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// Double-check after re-acquiring lock in case a concurrent caller started it.
	if m.done != nil {
		select {
		case <-m.done:
			lf := m.lockFile
			m.ports = nil
			m.done = nil
			m.cancel = nil
			m.lockFile = nil
			releaseTailcatLock(lf)
		default:
			if m.key == key && m.peer == peer {
				if addr, ok := m.ports[remotePort]; ok {
					releaseTailcatLock(lockFile)
					return addr, nil
				}
			}
			m.stopLocked()
		}
	}
	if life != nil && life.Err() != nil {
		releaseTailcatLock(lockFile)
		return "", errors.New("controller shutting down")
	}

	parent := life
	if parent == nil {
		parent = context.Background()
	}
	procCtx, cancel := context.WithCancel(parent)
	args := []string{
		"--key=" + key,
		"forward",
		"--bind=127.0.0.1",
		peer,
		"0:" + tailcatMailRemotePort,
		"0:" + tailcatClashRemotePort,
	}
	cmd := exec.CommandContext(procCtx, executable, args...)
	cmd.WaitDelay = 2 * time.Second
	// Minimal clean environment: no proxy env vars, no workbench tokens.
	cmd.Env = tailcatCleanEnv(executable)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		releaseTailcatLock(lockFile)
		return "", errors.New("Tailcat stderr unavailable")
	}
	if err := cmd.Start(); err != nil {
		cancel()
		releaseTailcatLock(lockFile)
		m.backoff = time.Now().Add(2 * time.Second)
		return "", errors.New("Tailcat could not start")
	}

	type bindResult struct {
		ports map[string]string
		err   error
	}
	ready := make(chan bindResult, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		scanner := bufio.NewScanner(stderr)
		found := map[string]string{}
		sent := false
		for scanner.Scan() {
			line := scanner.Text()
			if !sent {
				if match := tailcatForwardRow.FindStringSubmatch(line); len(match) == 3 {
					found[match[2]] = "127.0.0.1:" + match[1]
					if found[tailcatMailRemotePort] != "" && found[tailcatClashRemotePort] != "" {
						ready <- bindResult{ports: found}
						sent = true
					}
				}
			}
		}
		waitErr := cmd.Wait()
		if !sent {
			if waitErr == nil {
				waitErr = errors.New("Tailcat exited before binding ports")
			}
			ready <- bindResult{err: waitErr}
		}
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
	defer waitCancel()
	select {
	case res := <-ready:
		if res.err != nil {
			cancel()
			<-done
			releaseTailcatLock(lockFile)
			m.backoff = time.Now().Add(2 * time.Second)
			return "", errors.New("Tailcat forwarder failed to initialize")
		}
		m.key = key
		m.peer = peer
		m.ports = res.ports
		m.cancel = cancel
		m.done = done
		m.lockFile = lockFile
		m.backoff = time.Time{}
		writeTailcatLockLease(lockFile, peer, res.ports)
		go func(d chan struct{}) {
			<-d
			m.releaseExited(d)
		}(done)
		addr, ok := m.ports[remotePort]
		if !ok {
			return "", errors.New("Tailcat port not mapped")
		}
		return addr, nil
	case <-waitCtx.Done():
		cancel()
		<-done
		releaseTailcatLock(lockFile)
		m.backoff = time.Now().Add(2 * time.Second)
		return "", errors.New("Tailcat forwarder timed out while binding")
	}
}

func (m *tailcatManager) releaseExited(done chan struct{}) {
	m.mu.Lock()
	if m.done != done {
		m.mu.Unlock()
		return
	}
	lf := m.lockFile
	m.lockFile = nil
	m.done = nil
	m.ports = nil
	m.cancel = nil
	m.mu.Unlock()
	releaseTailcatLock(lf)
}

func (m *tailcatManager) invalidate(localAddr string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, addr := range m.ports {
		if addr == localAddr {
			m.stopLocked()
			return
		}
	}
}

func (m *tailcatManager) stopLocked() {
	cancel := m.cancel
	done := m.done
	lockFile := m.lockFile
	m.cancel = nil
	m.done = nil
	m.ports = nil
	m.lockFile = nil
	if cancel != nil {
		cancel()
	}
	if done != nil {
		m.mu.Unlock()
		<-done
		m.mu.Lock()
	}
	releaseTailcatLock(lockFile)
}

func (m *tailcatManager) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}
