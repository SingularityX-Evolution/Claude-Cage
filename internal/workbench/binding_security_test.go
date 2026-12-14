package workbench

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSSORejectsMissingControlPlaneAndStaleAdmin(t *testing.T) {
	for _, mode := range []string{"nil", "missing-key", "loopback", "disabled", "active"} {
		t.Run(mode, func(t *testing.T) {
			h := newSSOHarness(t)
			h.env["CAGE_SSO_ADMIN_SUBJECT"] = "subject-alice"
			switch mode {
			case "nil":
				h.server.mailCtl.bindingResolver = nil
			case "missing-key", "loopback":
				h.env[mailWatchBaseURLEnv] = "http://" + mailTailcatName
				if mode == "loopback" {
					h.env[mailWatchBaseURLEnv] = "http://127.0.0.1:12345"
				}
				h.env[mailWatchTokenEnv] = "fixture"
				h.server.mailCtl = h.server.newMailController()
				if len(h.server.mailCtl.streams) != 0 || h.server.remoteBindingActive() {
					t.Fatal("local bootstrap")
				}
			case "disabled":
				h.server.mailCtl.bindingResolver = &fakeBindingResolver{}
			}
			token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice")
			view := h.status(token)
			if !view.Employee.IsAdmin {
				t.Fatal("admin fixture")
			}
			if mode == "active" {
				if h.request("GET", "/api/mail/accounts/"+ssoTestAccountB+"/messages/bob-cage-pilot", token, "").Code != 403 || h.request("GET", "/api/claude-accounts/"+ssoTestAccountB+"/environment", token, "").Code != 403 {
					t.Fatal("admin cross-access")
				}
				return
			}
			if len(view.Employee.Accounts) > 0 {
				t.Fatal("local mapping used")
			}
			for _, path := range []string{"/api/mail", "/api/claude-accounts", "/api/browser/tabs"} {
				if got := h.request("GET", path, token, ""); got.Code != 403 || !strings.Contains(got.Body, claudeNotActivatedErrorCode) {
					t.Fatalf("%s: %d", path, got.Code)
				}
			}
		})
	}
}

func TestSSOConcurrentProvisionAndRestart(t *testing.T) {
	h := newSSOHarness(t)
	email := "fresh@singularity-x.ai"
	recipient := "fresh@example.com"
	h.server.mailCtl.bindingResolver.(*fakeBindingResolver).set(email, mailBindingResolution{SSOEmail: email, Activated: true, ClaudeEmail: recipient})
	session := ssoSession{Subject: "fresh", Email: email, EmailVerified: true}
	token := h.server.ssoService().sessions.create(session)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, view := h.server.syncSessionWithActivation(t.Context(), token, session, false)
			if !view.Activated || len(got.Accounts) != 1 {
				t.Error("admission failed")
			}
		}()
	}
	wg.Wait()
	h.server.mailCtl.mu.Lock()
	h.server.mailCtl.identities = map[string]string{}
	h.server.mailCtl.mu.Unlock()
	_, v := h.server.syncSessionWithActivation(t.Context(), token, session, true)
	list, err := h.server.loadClaudeAccounts()
	if !v.Activated || err != nil || len(list.Accounts) != 3 || list.Accounts[2].BoundMailbox != recipient {
		t.Fatal("registration did not persist")
	}
	list.Accounts[2].Email = "other@example.com"
	if err = h.server.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	if _, v = h.server.syncSessionWithActivation(t.Context(), token, session, true); v.Activated {
		t.Fatal("conflicting login admitted")
	}
}

type securityStream struct{}

func (securityStream) MailboxEvents(ctx context.Context, r string, after int64, limit int, wait time.Duration) (mailEventPage, error) {
	return mailEventPage{Recipient: r}, nil
}
func (securityStream) MailboxOriginal(context.Context, string, string) (mailOriginal, error) {
	return mailOriginal{}, context.Canceled
}

func TestMailConcurrentDynamicRebinding(t *testing.T) {
	h := newSSOHarness(t)
	c := h.server.mailCtl
	c.realtime = true
	c.streamService = securityStream{}
	c.testAccounts = map[string]bool{}
	id := ssoTestAccountA
	old := "alice+claude@singularity-x.ai"
	other := "other@example.com"
	bind := func(address string) {
		c.bindDynamic(t.Context(), h.server.profile, id, address, "employee@example.com")
	}
	bind(old)
	previous := c.streams[id]
	bind(other)
	if previous.life.Err() == nil {
		t.Fatal("old mailbox still running")
	}
	store := c.messages.forRecipient(other)
	if len(store.list(id)) != 0 {
		t.Fatal("old mail visible")
	}
	dir, _ := store.accountDir(id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wrong.eml"), rawTestOriginal(old, "secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.read(id, "wrong"); err == nil || len(store.list(id)) != 0 {
		t.Fatal("MIME mismatch")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 12; j++ {
				bind([]string{old, other}[j%2])
				for _, run := range []http.HandlerFunc{h.server.mailState, h.server.mailMessageDetail, h.server.mailCreateTask, h.server.mailRetrySync, h.server.mailOpenLink} {
					r := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
					r.Header.Set("Content-Type", "application/json")
					r.SetPathValue("id", id)
					r.SetPathValue("message", "wrong")
					run(httptest.NewRecorder(), r)
				}
			}
		}()
	}
	wg.Wait()
}

func TestMailBindingProofAndGrantHeaders(t *testing.T) {
	for _, subject := range []string{"", "other@example.com", "user@example.com"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Cage-SSO-Email") != "user@example.com" {
				t.Error("missing subject")
			}
			if r.URL.Path == "/v1/bindings/resolve" {
				if len(r.Header.Get("X-Cage-Subject-Proof")) != 140 {
					t.Error("unsigned subject")
				}
				fmt.Fprintf(w, `{"activated":true,"sso_email":%q,"claude_email":"mail@example.com","binding_grant":"issued"}`, subject)
				return
			}
			if r.Header.Get("X-Cage-Binding-Grant") != "issued" {
				t.Error("missing grant")
			}
			fmt.Fprint(w, `{"recipient":"mail@example.com","events":[]}`)
		}))
		client := newMailWatchClient(mailWatchConfig{baseURL: srv.URL, token: "fixture"})
		client.resolverKey = make([]byte, 32)
		res, err := client.ResolveBinding(t.Context(), "user@example.com")
		if (err == nil) != (subject == "user@example.com") {
			t.Fatal("subject mismatch")
		}
		if err == nil {
			ctx := withMailWatchSSOEmail(context.WithValue(t.Context(), mailGrantKey{}, res.Grant), subject)
			_, _ = client.MailboxEvents(ctx, res.ClaudeEmail, 0, 5, 0)
			_, _ = client.MailboxOriginal(ctx, res.ClaudeEmail, strings.Repeat("a", 64))
		}
		srv.Close()
	}
}

func TestAccountBrowserLoopbackPolicy(t *testing.T) {
	script := `
import runpy,sys,os,pathlib,tempfile
sys.argv=["relay","up","login","tools","18962"]
code=open("account-relay.py").read().split("asyncio.run(main())")[0]
exec(code)
async def check_relay():
 class Client:
  def write(self,data): assert data==bytes((5,0))
  async def drain(self): pass
 async def connect(ip,port):
  reader=asyncio.StreamReader()
  reader.feed_data(bytes((5,1,0,5,1,0,1))+socket.inet_aton(ip)+port.to_bytes(2,"big"))
  return await browser_peer(reader,Client())
 async def deny(ip,port):
  try: await connect(ip,port)
  except ValueError: return
  raise AssertionError((ip,port))
 async def reply(reader,writer):
  writer.write(b"ok")
  writer.close()
 async with await asyncio.start_server(reply,"127.0.0.1",0) as srv:
  port=srv.sockets[0].getsockname()[1]
  for ip in ["127.0.0.1","127.0.0.2","0.0.0.0","192.0.2.1"]:
   await deny(ip,port)
  callbacks[port]=time.monotonic()-1
  await deny("127.0.0.1",port)
  callbacks[port]=time.monotonic()+10
  reader,writer=await connect("127.0.0.1",port)
  assert await reader.read()==b"ok"
  writer.close()
  await writer.wait_closed()
  await deny("127.0.0.1",port)
asyncio.run(check_relay())
native=runpy.run_path("../cage/desktop-auth-browser.py")
os.environ["ACCOUNT_BROWSER_ROUTE"]="a"*24
flags=native["browser_flags"]("/tmp/test","en-US")
assert "--proxy-bypass-list=<-loopback>" in flags and "--proxy-server=socks5://127.0.0.1:15302" in flags
for port in [1,53,1023,15301,15302,15900,18500,18962]:
 assert not callback_port(port)
 try: native["register_callback"]("https://claude.ai/oauth/authorize?redirect_uri=http://localhost:%d/callback"%port,"a"*24)
 except ValueError: pass
 else: raise AssertionError(port)
with tempfile.TemporaryDirectory() as runtime:
 uri=native["navigation_file"]("https://claude.ai/magic-link#secret",runtime)
 page=next(pathlib.Path(runtime).glob("*.html"))
 assert "secret" not in uri and page.stat().st_mode & 0o777 == 0o600
`
	if out, err := exec.Command("python3", "-I", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

func TestSSORejectsUnsafePolicy(t *testing.T) {
	for _, mode := range []string{"no-node", "non-MY", "any", "static", "bad-env"} {
		h := newSSOHarness(t)
		cfg, err := loadConfig(h.server.configPath)
		if err != nil {
			t.Fatal(err)
		}
		switch mode {
		case "no-node":
			delete(h.env, "CAGE_TEAM_PROXY_NODE_ID")
		case "non-MY":
			cfg.ExitPolicy.CountryCode = "SG"
		case "any":
			cfg.ExitPolicy.Scope = "any"
		case "static":
			cfg.ExitPolicy.Mode = "static"
		case "bad-env":
			h.env["CAGE_TEAM_TIMEZONE"] = "../x"
		}
		if err = writePrivate(h.server.configPath, cfg); err != nil {
			t.Fatal(err)
		}
		token := h.loginAs("subject-alice", "alice@singularity-x.ai", "Alice")
		if h.request("GET", "/api/mail", token, "").Code != 403 {
			t.Fatal(mode)
		}
	}
}

func TestTailcatAliasesAndUnsafeDirectories(t *testing.T) {
	dir := t.TempDir()
	key, _ := writeTailcatTestCreds(t, dir)
	if err := os.Link(key, key+".alias"); err != nil {
		t.Fatal(err)
	}
	if validatePrivateTailcatFile(key) == nil {
		t.Fatal("hard-linked key accepted")
	}
	if err := os.Remove(key + ".alias"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key, key+".lock"); err != nil {
		t.Fatal(err)
	}
	if f, err := openTailcatFile(key+".lock", true); err == nil {
		f.Close()
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if validatePrivateTailcatFile(key) == nil {
		t.Fatal("writable parent")
	}
}

// A slow upstream may return bytes even after its context has been cancelled.
type revokedOriginal struct {
	data             []byte
	entered, release chan struct{}
}

func (service *revokedOriginal) MailboxEvents(_ context.Context, r string, _ int64, _ int, _ time.Duration) (mailEventPage, error) {
	return mailEventPage{Recipient: r, Events: []mailEvent{{Seq: 1, Recipient: r, Folder: "INBOX", SHA256: rawTestDigest(service.data)}}}, nil
}
func (service *revokedOriginal) MailboxOriginal(_ context.Context, r, id string) (mailOriginal, error) {
	close(service.entered)
	<-service.release
	return mailOriginal{Recipient: r, SHA256: id, Folder: "INBOX", Data: service.data}, nil
}

func TestMailLateOriginalAfterRevoke(t *testing.T) {
	recipient := "user@example.com"
	upstream := &revokedOriginal{rawTestOriginal(recipient, "late"), make(chan struct{}), make(chan struct{})}
	dir := t.TempDir()
	controller := &mailController{configured: true, streamService: upstream, messages: newMailMessageStore(dir)}
	ctx, cancel := context.WithCancel(t.Context())
	epoch := &bindingEpoch{Context: ctx, cancel: cancel, mailbox: recipient, grant: "grant"}
	controller.bindDynamic(epoch, dir, ssoTestAccountA, recipient, "subject@example.com")
	stream := controller.streams[ssoTestAccountA]
	done := make(chan error, 1)
	go func() { _, err := stream.syncOnce(t.Context(), 0); done <- err }()
	select {
	case <-upstream.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("fetch not started")
	}
	epoch.revoke()
	close(upstream.release)
	if err := <-done; err == nil || len(stream.messages.list(ssoTestAccountA)) != 0 || stream.snapshot().LastSeq != 0 {
		t.Fatal("late result committed")
	}
}

func TestSSOStartupNeverSyncsLocalMappings(t *testing.T) {
	h := newSSOHarness(t)
	h.env[mailWatchBaseURLEnv] = "http://" + mailTailcatName
	h.env[mailWatchTokenEnv] = "fixture"
	key, peer := writeTailcatTestCreds(t, t.TempDir())
	h.env["CAGE_TAILCAT_KEY_FILE"] = key
	h.env["CAGE_TAILCAT_ADDRESS_FILE"] = peer
	if err := os.WriteFile(filepath.Join(h.server.profile, "binding-resolver.key"), make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	c := h.server.newMailController()
	if !c.configured || len(c.identities) == 0 || len(c.streams) != 0 {
		t.Fatal("SSO must start with no subscriptions")
	}
}
