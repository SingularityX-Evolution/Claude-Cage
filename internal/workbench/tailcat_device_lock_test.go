package workbench

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestTailcatHelperProcess acts as a deterministic mock `tailcat` binary when
// invoked by the wrapper script created in writeFakeTailcatBin.
func TestTailcatHelperProcess(t *testing.T) {
	if os.Getenv("CAGE_FAKE_TAILCAT_HELPER") != "1" {
		return
	}
	args := []string{}
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	// Strip leading global flags like --key=<path>.
	subIdx := 0
	for subIdx < len(args) && strings.HasPrefix(args[subIdx], "-") {
		subIdx++
	}
	if subIdx >= len(args) {
		os.Exit(2)
	}
	switch args[subIdx] {
	case "genkey":
		keyPath := ""
		for _, a := range args[subIdx+1:] {
			if strings.HasPrefix(a, "--key=") {
				keyPath = strings.TrimPrefix(a, "--key=")
			}
		}
		if keyPath == "" {
			os.Exit(2)
		}
		priv := make([]byte, 32)
		pub := make([]byte, 32)
		_, _ = rand.Read(priv)
		_, _ = rand.Read(pub)
		payload, _ := json.Marshal(map[string]string{
			"Private": "privkey:" + hex.EncodeToString(priv),
			"Public":  "nodekey:" + hex.EncodeToString(pub),
		})
		if err := os.WriteFile(keyPath, payload, 0o600); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	case "forward":
		if logFile := os.Getenv("CAGE_FAKE_TAILCAT_SPAWN_LOG"); logFile != "" {
			if f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = fmt.Fprintf(f, "spawn pid=%d\n", os.Getpid())
				_ = f.Close()
			}
		}
		l1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			os.Exit(4)
		}
		defer l1.Close()
		l2, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			os.Exit(5)
		}
		defer l2.Close()

		acceptLoop := func(ln net.Listener) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}
		go acceptLoop(l1)
		go acceptLoop(l2)

		_, _ = fmt.Fprintf(os.Stderr, "%s -> remote localhost:%s\n", l1.Addr().String(), tailcatMailRemotePort)
		_, _ = fmt.Fprintf(os.Stderr, "%s -> remote localhost:%s\n", l2.Addr().String(), tailcatClashRemotePort)

		sig := make(chan os.Signal, 2)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		select {
		case <-sig:
		case <-time.After(30 * time.Second):
		}
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func writeFakeTailcatBin(t *testing.T, dir, spawnLog string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper helper is Unix-only")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "fake-tailcat")
	script := fmt.Sprintf("#!/bin/sh\nexport CAGE_FAKE_TAILCAT_HELPER=1\nexport CAGE_FAKE_TAILCAT_SPAWN_LOG=%q\nexec %q -test.run=^TestTailcatHelperProcess$ -- \"$@\"\n", spawnLog, exe)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

func countFakeSpawns(t *testing.T, spawnLog string) int {
	t.Helper()
	raw, err := os.ReadFile(spawnLog)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return 0
	}
	return len(lines)
}

func TestTailcatAutoGeneratesDistinctPerProfileDeviceKeys(t *testing.T) {
	binDir := t.TempDir()
	fakeBin := writeFakeTailcatBin(t, binDir, filepath.Join(binDir, "spawns.log"))

	makeProfile := func() (*Server, string) {
		s := testServer(t)
		addrPath := filepath.Join(s.profile, tailcatGatewayAddrFile)
		if err := os.WriteFile(addrPath, []byte("tcTestGatewayPeerAddress1234567890abcd\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.envLookup = func(key string) (string, bool) {
			if key == "CAGE_TAILCAT_BIN" {
				return fakeBin, true
			}
			return "", false
		}
		return s, addrPath
	}

	s1, _ := makeProfile()
	s2, _ := makeProfile()

	key1, peer1, err := s1.privateServices().resolveCredentials()
	if err != nil {
		t.Fatalf("profile 1 resolveCredentials failed: %v", err)
	}
	key2, peer2, err := s2.privateServices().resolveCredentials()
	if err != nil {
		t.Fatalf("profile 2 resolveCredentials failed: %v", err)
	}
	if peer1 != peer2 || !strings.HasPrefix(peer1, "tcTestGatewayPeerAddress") {
		t.Fatalf("unexpected peers: %q vs %q", peer1, peer2)
	}
	if key1 == key2 {
		t.Fatalf("distinct profiles reused the same key path: %s", key1)
	}
	if filepath.Base(key1) != tailcatDeviceKeyFile || filepath.Base(key2) != tailcatDeviceKeyFile {
		t.Fatalf("unexpected device key names: %s, %s", key1, key2)
	}

	raw1, err := os.ReadFile(key1)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := os.ReadFile(key2)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw1) == string(raw2) {
		t.Fatal("two profiles generated identical device private keys")
	}

	if runtime.GOOS != "windows" {
		for _, p := range []string{key1, key2} {
			info, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("device key %s has perm %#o, want 0600", p, info.Mode().Perm())
			}
		}
	}

	// Subsequent resolveCredentials calls must persist and reuse the exact same key.
	key1Again, _, err := s1.privateServices().resolveCredentials()
	if err != nil || key1Again != key1 {
		t.Fatalf("second resolveCredentials changed key: %q err=%v", key1Again, err)
	}
	raw1Again, err := os.ReadFile(key1Again)
	if err != nil || string(raw1Again) != string(raw1) {
		t.Fatal("device key was overwritten on second call")
	}

	// If real tailcat is installed on macOS, also verify genuine WireGuard keygen produces distinct 0600 JSON keys.
	if realBin, err := resolveTailcatBinary(""); err == nil {
		realDir1 := filepath.Join(t.TempDir(), "dev-a")
		realDir2 := filepath.Join(t.TempDir(), "dev-b")
		kA := filepath.Join(realDir1, tailcatDeviceKeyFile)
		kB := filepath.Join(realDir2, tailcatDeviceKeyFile)
		if err := ensureTailcatDeviceKey(realBin, kA); err != nil {
			t.Fatalf("real tailcat genkey A failed: %v", err)
		}
		if err := ensureTailcatDeviceKey(realBin, kB); err != nil {
			t.Fatalf("real tailcat genkey B failed: %v", err)
		}
		bA, err := os.ReadFile(kA)
		if err != nil {
			t.Fatal(err)
		}
		bB, err := os.ReadFile(kB)
		if err != nil {
			t.Fatal(err)
		}
		if string(bA) == string(bB) {
			t.Fatal("real tailcat genkey produced identical keys for distinct devices")
		}
	}
}

func TestTailcatKeyLockPreventsDuplicateForwardersAndRejectsExternalLease(t *testing.T) {
	dir := t.TempDir()
	spawnLog := filepath.Join(dir, "spawns.log")
	fakeBin := writeFakeTailcatBin(t, dir, spawnLog)

	keyPath := filepath.Join(dir, tailcatDeviceKeyFile)
	if err := os.WriteFile(keyPath, []byte(`{"Private":"privkey:`+strings.Repeat("ab", 32)+`","Public":"nodekey:test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	peerA := "tcTestGatewayPeerA1234567890abcdef"
	peerB := "tcTestGatewayPeerB1234567890abcdef"

	mgr1 := &tailcatManager{}
	mgr2 := &tailcatManager{}
	defer mgr1.close()
	defer mgr2.close()

	life, cancelLife := context.WithCancel(context.Background())
	defer cancelLife()

	// 1. Concurrent ensurePort from two independent managers sharing the same key & same peer
	//    must spawn EXACTLY ONE tailcat forward process and reject cross-controller reuse.
	var wg sync.WaitGroup
	addrs := make([]string, 2)
	errs := make([]error, 2)
	for i, mgr := range []*tailcatManager{mgr1, mgr2} {
		wg.Add(1)
		go func(idx int, m *tailcatManager) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			addrs[idx], errs[idx] = m.ensurePort(ctx, life, fakeBin, keyPath, peerA, tailcatMailRemotePort)
		}(i, mgr)
	}
	wg.Wait()

	if errs[0] != nil {
		errs[0], errs[1] = errs[1], errs[0]
		addrs[0], addrs[1] = addrs[1], addrs[0]
	}
	if errs[0] != nil || !errors.Is(errs[1], errTailcatKeyBusy) || addrs[1] != "" {
		t.Fatalf("external lease reused: %v", errs)
	}
	if got := countFakeSpawns(t, spawnLog); got != 1 {
		t.Fatalf("expected exactly 1 tailcat forward process for shared key, got %d", got)
	}
	if !probeTailcatLocalPort(context.Background(), addrs[0]) {
		t.Fatalf("active port probe failed for %s", addrs[0])
	}

	// 2. A third manager attempting to use the SAME key for a DIFFERENT peer must fail closed
	//    with errTailcatKeyBusy and MUST NOT spawn a second tailcat process.
	mgr3 := &tailcatManager{}
	defer mgr3.close()
	ctxDiff, cancelDiff := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelDiff()
	if _, err := mgr3.ensurePort(ctxDiff, life, fakeBin, keyPath, peerB, tailcatMailRemotePort); !errors.Is(err, errTailcatKeyBusy) {
		t.Fatalf("expected errTailcatKeyBusy for conflicting peer on locked key, got %v", err)
	}
	if got := countFakeSpawns(t, spawnLog); got != 1 {
		t.Fatalf("conflicting peer spawned duplicate tailcat process: spawns=%d", got)
	}

	// 3. Releasing the lock-owning manager allows a fresh manager to acquire <key>.lock cleanly.
	mgr1.close()
	mgr2.close()
	ctxAfter, cancelAfter := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelAfter()
	addrAfter, err := mgr3.ensurePort(ctxAfter, life, fakeBin, keyPath, peerB, tailcatMailRemotePort)
	if err != nil || addrAfter == "" {
		t.Fatalf("expected clean acquisition after lock release, got addr=%q err=%v", addrAfter, err)
	}
	if got := countFakeSpawns(t, spawnLog); got != 2 {
		t.Fatalf("expected spawn count 2 after clean handoff, got %d", got)
	}
	mgr3.close()

	// 4. External process holding <key>.lock with no healthy lease must fail closed with 0 new spawns.
	data, _ := tailcatContents(keyPath)
	identity, _ := tailcatIdentity(data)
	extLock, err := lockTailcatIdentity(identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockController(extLock); err != nil {
		_ = extLock.Close()
		t.Fatal(err)
	}
	defer releaseTailcatLock(extLock)

	mgr4 := &tailcatManager{}
	defer mgr4.close()
	ctxExt, cancelExt := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelExt()
	if _, err := mgr4.ensurePort(ctxExt, life, fakeBin, keyPath, peerA, tailcatMailRemotePort); !errors.Is(err, errTailcatKeyBusy) {
		t.Fatalf("expected errTailcatKeyBusy while external process holds lock, got %v", err)
	}
	if got := countFakeSpawns(t, spawnLog); got != 2 {
		t.Fatalf("external lock contention spawned duplicate tailcat process: spawns=%d", got)
	}
}
