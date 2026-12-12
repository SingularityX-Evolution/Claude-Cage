package workbench

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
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
)

var (
	tailcatPeer       = regexp.MustCompile(`^tc[A-Za-z0-9_-]{16,}$`)
	tailcatName       = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+tailcat$`)
	tailcatForwardRow = regexp.MustCompile(`127\.0\.0\.1:(\d+)\s*->\s*remote\s+localhost:(\d+)`)
)

type tailcatDialer func(context.Context, string, string) (net.Conn, error)

type privateServices struct {
	mail, clash, key, address, bin string
	life                           context.Context
	manager                        *tailcatManager
	dial                           tailcatDialer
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
	return privateServices{
		mail:    get("CAGE_TAILCAT_MAIL_HOST", mailTailcatName),
		clash:   get("CAGE_TAILCAT_CLASH_HOST", clashTailcatName),
		key:     strings.TrimSpace(key),
		address: strings.TrimSpace(address),
		bin:     strings.TrimSpace(bin),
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

func (p privateServices) validateCredentials() (string, error) {
	for _, path := range []string{p.key, p.address} {
		if path == "" || !filepath.IsAbs(path) || host.CheckPrivateFile(path) != nil {
			return "", errors.New("Tailcat requires a private key and peer address file")
		}
		info, err := os.Lstat(path)
		if err != nil || info.Size() <= 0 || info.Size() > 8192 || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
			return "", errors.New("invalid Tailcat file size or permissions")
		}
	}
	raw, err := os.ReadFile(p.address)
	peer := strings.TrimSpace(string(raw))
	if err != nil || len(peer) > 4096 || !tailcatPeer.MatchString(peer) {
		return "", errors.New("invalid private Tailcat peer address")
	}
	return peer, nil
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
			peer, err := p.validateCredentials()
			if err != nil {
				return nil, err
			}
			if p.manager == nil {
				return nil, errors.New("Tailcat manager unavailable")
			}
			localAddr, err := p.manager.ensurePort(ctx, p.life, p.bin, p.key, peer, remotePort)
			if err != nil {
				return nil, err
			}
			var dialer net.Dialer
			conn, dialErr := dialer.DialContext(ctx, "tcp", localAddr)
			if dialErr != nil {
				// Forwarder may have exited between health checks; reset and retry once.
				p.manager.invalidate(localAddr)
				localAddr, err = p.manager.ensurePort(ctx, p.life, p.bin, p.key, peer, remotePort)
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
// process for the controller lifetime, forwarding ephemeral loopback ports to
// mac-mini's allowed LocalMailWatch (18746) and ClashSubscription (18444)
// services over one warm WireGuard/DERP session.
type tailcatManager struct {
	mu      sync.Mutex
	key     string
	peer    string
	ports   map[string]string // remotePort -> "127.0.0.1:<ephemeralPort>"
	cancel  context.CancelFunc
	done    chan struct{}
	backoff time.Time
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
			m.ports = nil
			m.done = nil
			m.cancel = nil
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

	m.mu.Lock()
	defer m.mu.Unlock()
	// Double-check after re-acquiring lock in case a concurrent caller started it.
	if m.done != nil {
		select {
		case <-m.done:
			m.ports = nil
			m.done = nil
			m.cancel = nil
		default:
			if m.key == key && m.peer == peer {
				if addr, ok := m.ports[remotePort]; ok {
					return addr, nil
				}
			}
		}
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
	cmd.Env = []string{"PATH=" + filepath.Dir(executable)}
	if home, herr := os.UserHomeDir(); herr == nil {
		cmd.Env = append(cmd.Env, "HOME="+home)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return "", errors.New("Tailcat stderr unavailable")
	}
	if err := cmd.Start(); err != nil {
		cancel()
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
			m.backoff = time.Now().Add(2 * time.Second)
			return "", errors.New("Tailcat forwarder failed to initialize")
		}
		m.key = key
		m.peer = peer
		m.ports = res.ports
		m.cancel = cancel
		m.done = done
		m.backoff = time.Time{}
		addr, ok := m.ports[remotePort]
		if !ok {
			return "", errors.New("Tailcat port not mapped")
		}
		return addr, nil
	case <-waitCtx.Done():
		cancel()
		<-done
		m.backoff = time.Now().Add(2 * time.Second)
		return "", errors.New("Tailcat forwarder timed out while binding")
	}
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
	if m.cancel != nil {
		m.cancel()
	}
	done := m.done
	m.cancel = nil
	m.done = nil
	m.ports = nil
	if done != nil {
		m.mu.Unlock()
		<-done
		m.mu.Lock()
	}
}

func (m *tailcatManager) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}
