package workbench

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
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

func tailcatContents(path string) ([]byte, error) {
	f, err := openTailcatFile(path, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(b) == 0 || len(b) > 8192 {
		return nil, errors.New("invalid Tailcat file")
	}
	return b, nil
}

func tailcatIdentity(data []byte) (string, error) {
	var record struct{ Private string }
	if json.Unmarshal(data, &record) != nil || !strings.HasPrefix(record.Private, "privkey:") {
		return "", errors.New("invalid Tailcat key")
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(record.Private, "privkey:"))
	if err != nil {
		return "", errors.New("invalid Tailcat key")
	}
	defer clear(raw)
	key, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(key.PublicKey().Bytes()), nil
}
func validatePrivateTailcatFile(path string) error {
	data, err := tailcatContents(path)
	if err != nil {
		return err
	}
	_, err = tailcatIdentity(data)
	return err
}

func (p privateServices) validateCredentials() (string, error) {
	_, peer, err := p.resolveCredentials()
	return peer, err
}

func (p privateServices) resolveCredentials() (string, string, error) {
	raw, err := tailcatContents(p.address)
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
	lockFile, err := openTailcatFile(keyPath+".lock", true)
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
	tmpDir, err := os.MkdirTemp(dir, ".tailcat-gen-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	tmpPath := filepath.Join(tmpDir, "client.private.json")
	genCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(genCtx, executable, "genkey", "--client", "--key="+tmpPath)
	cmd.Env = tailcatCleanEnv(executable)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return errors.New("Tailcat failed to generate device key")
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

// Derive the node public key instead of trusting a mutable JSON label.
// Independent profiles that contain a copy of one key contend on one lock.
var tailcatLockOpen sync.Mutex

func lockTailcatIdentity(identity string) (*os.File, error) {
	tailcatLockOpen.Lock()
	defer tailcatLockOpen.Unlock()
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".cage-tailcat-locks")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	path := filepath.Join(dir, identity+".lock")
	f, err := openTailcatFile(path, true)
	// On Darwin simultaneous O_CREAT opens can race the initial directory
	// entry publication. Retry only ENOENT and repeat all descriptor checks.
	if errors.Is(err, os.ErrNotExist) {
		return openTailcatFile(path, true)
	}
	return f, err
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

// Never trust a port or PID from another controller's lease.
func acquireTailcatLock(identity string) (*os.File, error) {
	f, err := lockTailcatIdentity(identity)
	if err != nil {
		return nil, err
	}
	if err := lockController(f); err != nil {
		f.Close()
		return nil, errTailcatKeyBusy
	}
	return f, nil
}

func (p privateServices) transport(name, remotePort string) *http.Transport {
	return &http.Transport{
		// Private .tailcat routes MUST never consult HTTP_PROXY / HTTPS_PROXY / ALL_PROXY.
		Proxy:                 nil,
		DisableKeepAlives:     false,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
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
				conn, dialErr = dialer.DialContext(ctx, "tcp", localAddr)
				if dialErr != nil {
					return nil, dialErr
				}
			}
			if !p.manager.ownsConnection(ctx, conn, remotePort, peer) {
				conn.Close()
				return nil, errors.New("unverified Tailcat endpoint")
			}
			return conn, nil
		},
	}
}

// Confirm ownership after dialing and before writing any HTTP headers.
func (m *tailcatManager) ownsConnection(ctx context.Context, conn net.Conn, remotePort, peer string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	addr := conn.RemoteAddr().String()
	if m.done == nil || m.peer != peer || m.ports[remotePort] != addr || !isLoopbackHostPort(addr) {
		return false
	}
	select {
	case <-m.done:
		return false
	default:
	}
	if runtime.GOOS == "darwin" {
		// Inspect the actual accepted socket before the transport sends credentials.
		check, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" || m.pid <= 0 {
			return false
		}
		out, err := exec.CommandContext(check, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(m.pid), "-iTCP:"+port, "-Fn").Output()
		return err == nil && strings.Contains(string(out), "\nn"+addr+"->"+conn.LocalAddr().String()+"\n")
	}
	return processExists(m.pid)
}

type tailcatManager struct {
	start    sync.Mutex
	pid      int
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
	m.start.Lock()
	defer m.start.Unlock()
	data, err := tailcatContents(key)
	if err != nil {
		return "", err
	}
	defer clear(data)
	identity, err := tailcatIdentity(data)
	if err != nil {
		return "", err
	}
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
			if m.key == identity && m.peer == peer {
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

	lockFile, err := acquireTailcatLock(identity)
	if err != nil {
		return "", err
	}
	// Pass only the exact bytes checked above, never reopen the caller's path.
	privateDir, err := os.MkdirTemp(filepath.Dir(lockFile.Name()), "launch-")
	if err != nil {
		releaseTailcatLock(lockFile)
		return "", err
	}
	defer os.RemoveAll(privateDir)
	key = filepath.Join(privateDir, "client.private.json")
	if err = os.WriteFile(key, data, 0600); err != nil {
		releaseTailcatLock(lockFile)
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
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
		m.key = identity
		m.pid = cmd.Process.Pid
		m.peer = peer
		m.ports = res.ports
		m.cancel = cancel
		m.done = done
		m.lockFile = lockFile
		m.backoff = time.Time{}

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
