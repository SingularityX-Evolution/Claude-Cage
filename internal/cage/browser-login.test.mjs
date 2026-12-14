import assert from "node:assert/strict";
import http from "node:http";
import net from "node:net";
import test from "node:test";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { AccountLoginCookies } from "./browser-cookies.mjs";
import { registerAccountCallback, LoginBrowser, accountProxy, formatCDPDiagnostic, isClaudeSignIn } from "./browser-login.mjs";

test("login redirects and popups stay private, closing one login leaves the other open", async () => {
  const closed = [];
  let contexts = 0;
  const browser = new LoginBrowser(async (method, params, sessionId) => {
    if (method === "Target.createBrowserContext") return { browserContextId: String(++contexts) };
    if (method === "Target.createTarget") {
      assert.equal(params.url, "about:blank", "login must be prepared before navigation");
      assert.equal(params.windowState, "fullscreen", "Chromium must create a fullscreen browser window");
      return { targetId: "tab-" + params.browserContextId };
    }
    if (method === "Page.navigate") assert.equal(sessionId, "prepared-page");
    if (method === "Target.disposeBrowserContext") closed.push(params.browserContextId);
  });
  const page = { url: "https://claude.ai/oauth/authorize?state=secret", title: "secret" };
  assert.equal(browser.tab(page), page);
  for (const id of ["a", "b"]) {
    await browser.open(id.repeat(24), page.url, async tab => {
      assert.equal(browser.tab(tab).url, "https://claude.ai");
      return "prepared-page";
    });
  }
  const popup = { ...page, targetId: "popup", browserContextId: "1", url: "http://localhost:9123/callback?code=secret" };
  const privateTab = browser.tab(popup);
  assert.equal(privateTab.title, "账号授权");
  assert.equal(privateTab.url, "http://localhost:9123");
  await browser.finish("a".repeat(24));
  assert.deepEqual(closed, ["1"]);
  assert.equal(browser.tab(popup, privateTab).url, privateTab.url);
  await browser.finish("b".repeat(24));
  assert.deepEqual(closed, ["1", "2"]);
});

test("regular account cookies survive a browser restart without entering other logins", async t => {
  const root = await mkdtemp(join(tmpdir(), "login-cookies-"));
  t.after(() => rm(root,{recursive:true, force:true}));
  const authorization = "https://claude.ai/oauth/authorize?state=synthetic";
  const a = "a".repeat(24), b = "b".repeat(24);
  const cookie = {name:"test", value:"account-a-only", domain:"claude.ai",path:"/",secure:true,httpOnly:true,session:true};
  function launch() {
    const contexts=new Map();
    let sequence=0;
    const cdp=async (action,params) => {
      if (action==="Target.createBrowserContext") {
        const id=String(++sequence); contexts.set(id,[]); return {browserContextId:id};
      }
      if (action==="Target.createTarget") return {targetId:"tab-"+sequence};
      if (action==="Storage.getCookies") return {cookies:contexts.get(params.browserContextId)};
      if (action==="Storage.setCookies") contexts.set(params.browserContextId,params.cookies.map(c => ({...c, domain:c.domain || new URL(c.url).hostname})));
      if (action==="Target.disposeBrowserContext") contexts.delete(params.browserContextId);
    };
    return {browser:new LoginBrowser(cdp,new AccountLoginCookies(root)),contexts};
  }
  const first=launch();
  await first.browser.open(a,authorization,async ({browserContextId})=>{
    first.contexts.set(browserContextId,[cookie]); return "session";
  },{private:false,account:a});
  await first.browser.finish(a);
  assert.equal(first.contexts.size,0);
  assert.ok(!(await readFile(join(root,a))).includes(Buffer.from(cookie.value)));
  const second=launch();
  for(const [account,privateMode,want] of [[b,false,[]],[a,true,[]],[a,false,[cookie.value]]]){
    await second.browser.open(account,authorization,async ({browserContextId})=>{
      assert.deepEqual(second.contexts.get(browserContextId).map(c=>c.value),want);
      return "session";
    },{private:privateMode,account});
    await second.browser.finish(account);
  }
});

test("only official sign-in paths opt external links into login handling", () => {
  for (const address of ["https://claude.ai/login/app-google-auth","https://claude.com/cai/login/app-google-auth","https://claude.ai/magic-link","https://claude.ai/sso-callback","https://claude.ai/login/sso-providers","https://claude.com/cai/oauth/authorize?state=one","https://api.workos.com/sso/authorize?redirect_uri=https://claude.ai/sso-callback","https://accounts.google.com/o/oauth2/v2/auth?redirect_uri=https://claude.com/auth"])
    assert.equal(isClaudeSignIn(address), true, address);
  for (const address of ["https://claude.ai/chat/123","https://claude.ai.example.org/login","https://docs.example.org/login","https://claude.ai:445/login","https://api.workos.com/sso/authorize","https://api.workos.com/sso/authorize?redirect_uri=https://example.org/auth","https://accounts.google.com/o/oauth2/v2/auth?redirect_uri=https://claude.ai.example.org/auth"])
    assert.equal(isClaudeSignIn(address), false, address);
  assert.equal(isClaudeSignIn("https://api.workos.com/sso/authorize", true), true);
});

test("slow Page.navigate hands off the live login tab instead of disposing it (#791)", async () => {
  const timeouts = new Map();
  const disposed = [];
  let finishNavigate;
  const navigatePending = new Promise((resolve, reject) => {
    finishNavigate = { resolve, reject };
  });
  const browser = new LoginBrowser(
    (method, params, sessionId, timeout) => {
      timeouts.set(method, timeout);
      if (method === "Target.createBrowserContext") return Promise.resolve({ browserContextId: "ctx-1" });
      if (method === "Target.createTarget") return Promise.resolve({ targetId: "tab-1" });
      if (method === "Page.navigate") {
        assert.equal(sessionId, "session-1");
        return navigatePending;
      }
      if (method === "Target.disposeBrowserContext") {
        disposed.push(params.browserContextId);
        return Promise.resolve({});
      }
      return Promise.resolve({});
    },
    undefined,
    { commandTimeout: 12000, navigateTimeout: 30000, navigateWait: 25 },
  );

  const opened = await browser.open(
    "c".repeat(24),
    "https://claude.ai/oauth/authorize?state=slow-proxy",
    async () => "session-1",
  );
  assert.deepEqual(opened, { id: "tab-1", incognito: true });
  assert.deepEqual(disposed, [], "slow navigation must not dispose the login browser context");
  assert.equal(timeouts.get("Target.createBrowserContext"), 12000);
  assert.equal(timeouts.get("Target.createTarget"), 12000);
  assert.equal(timeouts.get("Page.navigate"), 30000);

  // Late failure after handoff is logged cleanly without an unhandled rejection.
  const errors = [];
  const origError = console.error;
  console.error = (...args) => errors.push(args.join(" "));
  try {
    finishNavigate.reject(new Error("Browser command timed out: Page.navigate"));
    await new Promise(resolve => setTimeout(resolve, 10));
  } finally {
    console.error = origError;
  }
  assert.ok(errors.some(line => line.includes("stage=navigate") && line.includes("Page/navigate")), errors.join("\n"));

  await browser.finish("c".repeat(24));
  assert.deepEqual(disposed, ["ctx-1"]);
});

test("login visibility is reconciled after a deferred navigation commits", async t => {
  const navigation = Promise.withResolvers();
  const synced = Promise.withResolvers();
  const steps = [];
  const browser = new LoginBrowser(async method => {
    if (method === "Target.createBrowserContext") return { browserContextId: "context" };
    if (method === "Target.createTarget") return { targetId: "target" };
    if (method === "Page.navigate") return navigation.promise;
  }, undefined, { navigateWait: 1, syncVisibility: () => { steps.push("sync"); synced.resolve(); } });
  // The production navigation timer is unref'd. Model the live CDP connection.
  const connection = setInterval(() => {}, 1000);
  t.after(() => clearInterval(connection));
  t.after(() => browser.shutdown());
  await browser.open("a".repeat(24), "https://claude.ai/login", async () => { steps.push("activate"); return "session"; });
  assert.deepEqual(steps, ["activate"]);
  navigation.resolve({});
  await synced.promise;
  assert.deepEqual(steps, ["activate", "sync"]);
});

test("login open failures log stage and redaction-safe CDP method and still clean up (#791)", async () => {
  const cases = [
    {
      name: "create-context",
      failAt: "Target.createBrowserContext",
      wantStage: "stage=create-context",
      wantMethod: "Target/createBrowserContext",
    },
    {
      name: "create-target",
      failAt: "Target.createTarget",
      wantStage: "stage=create-target",
      wantMethod: "Target/createTarget",
    },
    {
      name: "navigate",
      failAt: "Page.navigate",
      wantStage: "stage=navigate",
      wantMethod: "Page/navigate",
    },
  ];
  for (const tc of cases) {
    const disposed = [];
    const errors = [];
    const origError = console.error;
    console.error = (...args) => errors.push(args.join(" "));
    try {
      const browser = new LoginBrowser(async (method, params) => {
        if (method === tc.failAt) throw new Error(`Browser command timed out: ${method}`);
        if (method === "Target.createBrowserContext") return { browserContextId: "ctx-" + tc.name };
        if (method === "Target.createTarget") return { targetId: "tab-" + tc.name };
        if (method === "Target.disposeBrowserContext") {
          disposed.push(params.browserContextId);
          throw new Error("dispose failed");
        }
      });
      await assert.rejects(
        browser.open("d".repeat(24), "https://claude.ai/oauth/authorize?state=fail", async () => "session"),
        /授权页面未能打开/,
      );
    } finally {
      console.error = origError;
    }
    assert.ok(
      errors.some(line => line.includes(tc.wantStage) && line.includes(tc.wantMethod)),
      `${tc.name}: unexpected error logs: ${errors.join(" | ")}`,
    );
    if (tc.failAt !== "Target.createBrowserContext") {
      assert.deepEqual(disposed, ["ctx-" + tc.name], `${tc.name}: context should be disposed`);
    }
  }
});

test("CDP diagnostics retain method names and omit sensitive URLs", () => {
  assert.equal(
    formatCDPDiagnostic(new Error("Browser command timed out: Target.createTarget")),
    "Browser command timed out: Target/createTarget",
  );
  assert.equal(
    formatCDPDiagnostic(new Error("Browser command timed out: Page.navigate at example.com")),
    "Browser command timed out: Page/navigate at example.com",
  );
  assert.equal(
    formatCDPDiagnostic(new Error("Page.navigate failed at https://claude.ai/magic-link#mail-fixture")),
    "Page/navigate failed at [url]",
  );
});

test("a signed-in Claude homepage can resume its own Code authorization in the same tab", async () => {
  const navigations = [];
  let targets = 0;
  const browser = new LoginBrowser(async (method, params, session) => {
    if (method === "Target.createBrowserContext") return { browserContextId: "context-" + targets };
    if (method === "Target.createTarget") return { targetId: "tab-" + ++targets };
    if (method === "Page.navigate") navigations.push([session, params.url]);
    return {};
  });
  const id = "a".repeat(24);
  const url = "https://claude.com/cai/oauth/authorize?state=fixture";
  await browser.open(id, url, async () => "original");
  const tab = browser.tab({ targetId: "tab-1", url: "https://claude.ai/new", title: "private" });
  const popup = browser.tab({ targetId: "popup", openerId: "tab-1", url: "https://claude.ai/new" });
  assert.equal(popup.resumeAuthorization, false);
  await assert.rejects(browser.resumeAuthorization("popup", async () => "popup-session"));
  assert.equal(tab.resumeAuthorization, true);
  assert.equal(JSON.stringify(tab).includes("fixture"), false);
  await browser.resumeAuthorization("tab-1", async () => "original");
  assert.deepEqual(navigations, [["original", url], ["original", url]]);
  assert.equal(targets, 1);
  await browser.finish(id);
  await assert.rejects(browser.resumeAuthorization("tab-1", async () => "original"));
});

test("simultaneous routed logins get separate loopback listeners and route localhost callbacks through account proxy", async t => {
  const contexts = [];
  const browser = new LoginBrowser(async (method, params) => {
    if (method === "Target.createBrowserContext") {
      contexts.push(params);
      return { browserContextId: String(contexts.length) };
    }
    if (method === "Target.createTarget") return { targetId: "tab-" + params.browserContextId };
  });
  t.after(() => browser.shutdown());
  await Promise.all(["a".repeat(24), "b".repeat(24)].map(id =>
    browser.open(id, "https://claude.ai/login", async tab => tab.targetId, { account: id, route: id })
  ));
  assert.equal(contexts.length, 2);
  assert.notEqual(contexts[0].proxyServer, contexts[1].proxyServer);
  for (const { proxyServer, proxyBypassList } of contexts) {
    const listener = new URL(proxyServer);
    assert.equal(listener.hostname, "127.0.0.1");
    assert.equal(listener.protocol, "socks5:");
    assert.equal(proxyBypassList, "<-loopback>");
  }
});

test("accountProxy forwards localhost OAuth callback requests through browser.sock", async t => {
  const callbackRequests = [];
  const callbackServer = http.createServer((req, res) => {
    callbackRequests.push(req.url);
    res.writeHead(200, { "Content-Type": "text/plain" });
    res.end("oauth-callback-ok");
  });
  await new Promise(resolve => callbackServer.listen(0, "127.0.0.1", resolve));
  t.after(() => new Promise(resolve => callbackServer.close(resolve)));
  const callbackPort = callbackServer.address().port;

  const sockDir = await mkdtemp(join(tmpdir(), "cage-account-proxy-"));
  t.after(() => rm(sockDir, { recursive: true, force: true }));
  const mockSockPath = join(sockDir, "browser.sock");

  const socksTargets = [];
  const mockBrowserSock = net.createServer(client => {
    let stage = 0;
    let buf = Buffer.alloc(0);
    const onData = chunk => {
      buf = Buffer.concat([buf, chunk]);
      if (stage === 0) {
        if (buf.length < 2) return;
        const nMethods = buf[1];
        if (buf.length < 2 + nMethods) return;
        assert.equal(buf[0], 0x05);
        buf = buf.subarray(2 + nMethods);
        stage = 1;
        client.write(Buffer.from([0x05, 0x00]));
      }
      if (stage === 1) {
        if (buf.length < 5) return;
        assert.equal(buf[0], 0x05);
        assert.equal(buf[1], 0x01); // CONNECT
        assert.equal(buf[3], 0x03); // DOMAINNAME
        const hostLen = buf[4];
        if (buf.length < 5 + hostLen + 2) return;
        const host = buf.subarray(5, 5 + hostLen).toString("utf8");
        const port = buf.readUInt16BE(5 + hostLen);
        const rest = buf.subarray(5 + hostLen + 2);
        socksTargets.push({ host, port });
        stage = 2;
        client.off("data", onData);
        const upstream = net.connect({ host: "127.0.0.1", port }, () => {
          client.write(Buffer.from([0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0]));
          if (rest.length) upstream.write(rest);
          client.pipe(upstream).pipe(client);
        });
        upstream.on("error", () => client.destroy());
        client.on("error", () => upstream.destroy());
      }
    };
    client.on("data", onData);
  });
  await new Promise(resolve => mockBrowserSock.listen(mockSockPath, resolve));
  t.after(() => new Promise(resolve => mockBrowserSock.close(resolve)));

  const proxy = await accountProxy("a".repeat(24), mockSockPath);
  t.after(() => proxy.close());
  assert.equal(proxy.options.proxyBypassList, "<-loopback>");
  const proxyUrl = new URL(proxy.options.proxyServer);
  assert.equal(proxyUrl.protocol, "socks5:");
  assert.equal(proxyUrl.hostname, "127.0.0.1");

  const responseText = await new Promise((resolve, reject) => {
    const sock = net.connect({ host: "127.0.0.1", port: Number(proxyUrl.port) });
    let stage = 0;
    let buf = Buffer.alloc(0);
    let httpData = "";
    sock.on("error", reject);
    sock.on("connect", () => {
      sock.write(Buffer.from([0x05, 0x01, 0x00]));
    });
    sock.on("data", chunk => {
      if (stage < 2) {
        buf = Buffer.concat([buf, chunk]);
        if (stage === 0 && buf.length >= 2) {
          assert.deepEqual(buf.subarray(0, 2), Buffer.from([0x05, 0x00]));
          buf = buf.subarray(2);
          stage = 1;
          const hostBuf = Buffer.from("localhost", "utf8");
          const portBuf = Buffer.alloc(2);
          portBuf.writeUInt16BE(callbackPort, 0);
          sock.write(Buffer.concat([Buffer.from([0x05, 0x01, 0x00, 0x03, hostBuf.length]), hostBuf, portBuf]));
        }
        if (stage === 1 && buf.length >= 10) {
          assert.equal(buf[0], 0x05);
          assert.equal(buf[1], 0x00);
          const trailing = buf.subarray(10);
          if (trailing.length) httpData += trailing.toString("utf8");
          stage = 2;
          sock.write(
            `GET /callback?code=auth-code-123&state=ok HTTP/1.1\r\n` +
            `Host: localhost:${callbackPort}\r\n` +
            `Connection: close\r\n\r\n`,
          );
        }
        return;
      }
      httpData += chunk.toString("utf8");
    });
    sock.on("end", () => resolve(httpData));
  });

  assert.deepEqual(socksTargets, [{ host: "localhost", port: callbackPort }]);
  assert.deepEqual(callbackRequests, ["/callback?code=auth-code-123&state=ok"]);
  assert.match(responseText, /HTTP\/1\.1 200 OK/);
  assert.match(responseText, /oauth-callback-ok/);
});

test("account login requests use their selected language before navigation", async t => {
  const calls = [];
  let next = 0;
  const browser = new LoginBrowser(async (method, params, sessionId) => {
    calls.push({ method, params, sessionId });
    if (method === "Target.createBrowserContext") return { browserContextId: String(++next) };
    if (method === "Target.createTarget") return { targetId: "tab-" + params.browserContextId };
  });
  t.after(() => browser.shutdown());
  const open = (id, language) => browser.open(id, "https://claude.ai/login", async tab => tab.targetId, { account: id, language });
  const results = await Promise.all([open("a".repeat(24), "en-us"), open("b".repeat(24), "es-419")]);
  for (const [index, language] of ["en-US", "es-419"].entries()) {
    const session = calls.filter(call => call.sessionId === results[index].id);
    assert.deepEqual(session.map(call => call.method), ["Network.enable", "Network.setExtraHTTPHeaders", "Page.navigate"]);
    assert.deepEqual(session[1].params.headers, { "Accept-Language": language });
  }
  for (const language of ["", undefined]) {
    const { id } = await open("c".repeat(24), language);
    assert.deepEqual(calls.filter(call => call.sessionId === id).map(call => call.method), ["Page.navigate"]);
  }
});

test("invalid login languages fail validation before any browser commands", async () => {
  const browser = new LoginBrowser(() => assert.fail("unexpected browser command"));
  const account = "a".repeat(24);
  for (const language of ["en-12", "en\r\nOther: value", " en-US", "en-US ", "--lang", "iw-IL"]) {
    await assert.rejects(
      browser.open(account, "https://claude.ai/login", () => {}, { account, language }),
      { name: "Error", message: "Invalid account language" },
    );
  }
});

function mailBrowserFixture(t) {
  const calls = [], targets = new Map(), jars = new Map(), loaded = [];
  let sequence = 0;
  const cdp = async (method, params, sessionId) => {
    calls.push({ method, params, sessionId });
    switch (method) {
      case "Target.createBrowserContext": {
        const id = "context-" + ++sequence;
        jars.set(id, []);
        return { browserContextId: id };
      }
      case "Target.createTarget": {
        if (params.newWindow) assert.equal(params.windowState, "fullscreen");
        const tab = { targetId: "tab-" + ++sequence, type: "page", browserContextId: params.browserContextId };
        targets.set(tab.targetId, tab);
        return tab;
      }
      case "Target.getTargets": return { targetInfos: [...targets.values()] };
      case "Storage.setCookies": jars.set(params.browserContextId, params.cookies); break;
      case "Storage.getCookies": return { cookies: jars.get(params.browserContextId) };
    }
    return {};
  };
  const browser = new LoginBrowser(cdp, {
    load: async account => { loaded.push(account); return [{ name: "fixture", value: account, domain: "example.test" }]; },
    save: async () => {},
  });
  t.after(() => browser.shutdown());
  const activate = async tab => {
    const snapshot = browser.tab(tab);
    if (snapshot.login) assert.doesNotMatch(JSON.stringify(snapshot), /#|state=/);
    return tab.targetId;
  };
  return { browser, cdp, calls, targets, jars, loaded, activate };
}

test("mail reuses the live authorization tab and repairs a missing target in its original context", async t => {
  const { browser, cdp, calls, targets, activate } = mailBrowserFixture(t);
  const account = "a".repeat(24), options = { account, route: account, language: "ms-MY" };
  const oauth = "https://claude.ai/oauth/authorize?state=fixture";
  const magic = "https://claude.ai/magic-link#mail-fixture";
  const original = await browser.open(account, oauth, activate, options);
  const entry = browser.logins.get(account), browserContextId = entry.profile.browserContextId;
  const popup = await cdp("Target.createTarget", { browserContextId });
  browser.tab({ ...popup, openerId: original.id, url: "about:blank" });
  for (const expected of [original.id, popup.targetId, null]) {
    const result = await browser.openMailLink(magic, activate, options);
    if (expected) assert.equal(result.id, expected);
    else assert.equal(targets.get(result.id).browserContextId, browserContextId);
    assert.deepEqual(result, { id: result.id, incognito: true, login: true, title: "账号授权" });
    assert.equal(browser.logins.get(account), entry);
    assert.equal(entry.authorization.targetId, result.id);
    const snapshot = browser.tab({ targetId: result.id, url: magic, title: "private" });
    assert.equal(snapshot.url, "https://claude.ai");
    assert.equal(snapshot.title, "账号授权");
    assert.equal(calls.at(-2).params.headers["Accept-Language"], "ms-MY");
    assert.deepEqual(calls.at(-1), { method: "Page.navigate", params: { url: magic }, sessionId: result.id });
    assert.ok(browser.tab({ targetId: result.id, url: "https://claude.ai/new" }).resumeAuthorization);
    await browser.resumeAuthorization(result.id, id => id);
    assert.equal(calls.at(-1).params.url, oauth);
    targets.delete(result.id);
  }
  await assert.rejects(browser.openMailLink(magic, activate, { account }), /出口/);
  assert.equal(calls.filter(call => call.method === "Target.createBrowserContext").length, 1);
});

test("standalone mail tabs share only their persistent account and route, with language set before navigation", async t => {
  const { browser, calls, jars, loaded, activate } = mailBrowserFixture(t);
  const a = "a".repeat(24), b = "b".repeat(24);
  const open = async (account, route, url) => {
    const result = await browser.openMailLink(url, activate, { account, route, language: "ms-MY" });
    assert.equal(result.incognito, false);
    const entry = browser.targets.get(result.id);
    assert.equal(browser.accountProfiles.get((route || "shared") + ":" + account), entry.profile);
    assert.equal(jars.get(entry.profile.browserContextId)[0].value, account);
    const commands = calls.filter(c => c.sessionId === result.id);
    assert.deepEqual(commands.map(c => c.method), ["Network.enable", "Network.setExtraHTTPHeaders", "Page.navigate"]);
    assert.equal(commands[1].params.headers["Accept-Language"], "ms-MY");
    assert.equal(commands[2].params.url, url);
    return { result, profile: entry.profile };
  };
  const magic = "https://claude.ai/magic-link#standalone-fixture";
  const official = await open(a, a, magic);
  assert.equal(official.result.login, true);
  assert.equal(browser.tab({ targetId: official.result.id, url: magic }).url, "https://claude.ai");
  const external = await open(a, a, "http://example.test:8080/mail");
  assert.equal(external.result.login, false);
  assert.equal(external.profile, official.profile);
  assert.match(external.profile.proxy.options.proxyServer, /^socks5:\/\/127\.0\.0\.1:/);
  const other = await open(b, b, "https://example.test/");
  assert.notEqual(other.profile.browserContextId, official.profile.browserContextId);
  assert.notEqual(other.profile.proxy.options.proxyServer, official.profile.proxy.options.proxyServer);
  const shared = await open(a, "", "http://example.test:8081/");
  assert.notEqual(shared.profile, official.profile);
  assert.equal(shared.profile.proxy, undefined);
  assert.deepEqual(loaded, [a, b, a]);
});

test("invalid mail routing inputs never reach Chromium", async () => {
  const browser = new LoginBrowser(() => assert.fail("unexpected browser command"));
  const account = "a".repeat(24);
  for (const options of [{}, { account: "invalid" }, { account, route: "invalid" }, { account, language: "en\r\n" }]) {
    await assert.rejects(browser.openMailLink("https://example.test/", () => {}, options));
  }
  for (const url of ["file:///tmp/mail", "http://name:password@example.test/", "http://claude.ai/login", "https://claude.ai:8443/magic-link"]) {
    await assert.rejects(browser.openMailLink(url, () => {}, { account }));
  }
});

test("account registration rejects reserved loopback callbacks before IPC", async () => {
  for (const port of [53, 443, 1023, 15301, 15302, 15900, 18500, 18962]) {
    const login = new URL("https://claude.ai/oauth/authorize");
    login.searchParams.set("redirect_uri", "http://127.0.0.1:" + port + "/callback");
    await assert.rejects(registerAccountCallback("a".repeat(24), login), /授权回调无效/);
  }
});
