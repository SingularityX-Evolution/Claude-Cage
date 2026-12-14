import net from "node:net";
import { randomUUID } from "node:crypto";

const official = new Set(["claude.ai", "claude.com", "console.anthropic.com", "platform.claude.com", "platform.anthropic.com"]);
export function isClaudeSignIn(address, explicitLogin = false) {
  let url;
  try { url = new URL(address); } catch { return false; }
  if (url.protocol !== "https:" || url.username || url.password || url.port) return false;
  if (official.has(url.hostname)) return /^\/(?:cai\/)?(?:login|auth|oauth|sso|sso-callback|magic-link|desktop\/(?:authorize|callback)|api\/auth)(?:\/|$)/.test(url.pathname);
  const provider = (url.hostname === "api.workos.com" && url.pathname.startsWith("/sso/")) ||
    (url.hostname === "accounts.google.com" && /^\/o\/oauth2\//.test(url.pathname));
  if (!provider || explicitLogin) return provider;
  const redirects = url.searchParams.getAll("redirect_uri");
  if (redirects.length !== 1) return false;
  try {
    const callback = new URL(redirects[0]);
    return callback.protocol === "https:" && !callback.username && !callback.password &&
      !callback.port && official.has(callback.hostname);
  } catch { return false; }
}

// Chrome accepts TCP proxy URLs. The only upstream of this loopback listener
// is the selected account's Unix socket; the relay resolves every name there,
// including localhost OAuth callbacks inside the account's isolated netns.
export async function accountProxy(route, socketPath = `/run/account-routes/${route}/browser.sock`) {
  if (!/^[a-f0-9]{24}$/.test(route)) throw new Error("账号出口无效");
  const sockets = new Set();
  const server = net.createServer(client => {
    const remote = net.connect({ path: socketPath });
    for (const [socket, peer] of [[client, remote], [remote, client]]) {
      sockets.add(socket);
      socket.on("error", () => socket.destroy());
      socket.on("close", () => { sockets.delete(socket); peer.destroy(); });
    }
    client.pipe(remote).pipe(client);
  });
  await new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", resolve);
  });
  return {
    options: { proxyServer: "socks5://127.0.0.1:" + server.address().port, proxyBypassList: "<-loopback>" },
    close() { server.close(); for (const socket of sockets) socket.destroy(); },
  };
}

const cdpMethodPattern = /\b(Target|Page|Browser|Storage|Runtime|Emulation|Input|Network|Extensions|Security|DOM)\.([A-Za-z][A-Za-z0-9]*)\b/g;

// Rewrite fixed CDP Domain.method tokens so diagnostic host redaction keeps
// the exact failing protocol method instead of collapsing it to "[host]".
export function formatCDPDiagnostic(error) {
  const message = String(error?.message || error || "unknown error");
  return message.replace(/https?:\/\/[^\s]+/gi, "[url]").replace(cdpMethodPattern, "$1/$2");
}

function canonicalLoginLanguage(value) {
  if (value === undefined || value === "") return;
  if (typeof value === "string" && value.length <= 63 && /^[A-Za-z]{2,3}(?:-[A-Za-z0-9]{2,8})*$/.test(value)) {
    try {
      const [canonical] = Intl.getCanonicalLocales(value);
      if (canonical.toLowerCase() === value.toLowerCase()) return canonical;
    } catch (err) {
      if (!(err instanceof RangeError)) throw err;
    }
  }
  throw new Error("Invalid account language");
}

// A login controls only its own targets. Even in a regular profile, redirects
// and popup URLs must never expose codes or state to the controller.
// The registration socket is private to the selected account relay. Only
// submit the listener port, never the login URL or its OAuth parameters.
export async function registerAccountCallback(route, url) {
  if (!route || !official.has(url.hostname) || !/^\/(cai\/)?oauth\/authorize$/.test(url.pathname)) return;
  const targets = url.searchParams.getAll("redirect_uri");
  if (!targets.length) return;
  if (targets.length !== 1) throw new Error("授权回调无效");
  const target = new URL(targets[0]);
  if (target.protocol !== "http:") return;
  const port = Number(target.port);
  if (!["127.0.0.1", "localhost"].includes(target.hostname) || target.username || target.password ||
      target.pathname !== "/callback" || port < 1024 || [15301, 15302, 15900, 18500, 18962].includes(port))
    throw new Error("授权回调无效");
  await new Promise((resolve, reject) => {
    const socket = net.connect({ path: `/run/account-routes/${route}/browser.sock.callback` });
    const fail = () => { socket.destroy(); reject(new Error("授权回调无效")); };
    socket.setTimeout(2000, fail);
    socket.once("error", fail).once("end", fail);
    socket.once("data", data => {
      if (data.toString() !== "1") return fail();
      socket.destroy();
      resolve();
    });
    socket.write(Buffer.from([port >> 8, port & 255]));
  });
}

export class LoginBrowser {
  constructor(cdp, cookies, { commandTimeout = 12000, navigateTimeout = 30000, navigateWait = 3000, syncVisibility } = {}) {
    this.cookies = cookies;
    this.cdp = cdp;
    this.commandTimeout = commandTimeout;
    this.navigateTimeout = navigateTimeout;
    this.navigateWait = navigateWait;
    this.syncVisibility = syncVisibility;
    this.logins = new Map();
    this.contexts = new Map();
    this.targets = new Map();
    this.accountProfiles = new Map();
  }

  tab(raw, previous) {
    const entry = this.targets.get(raw.targetId) || this.targets.get(raw.openerId) || this.contexts.get(raw.browserContextId);
    if (!entry && !previous?.login) return raw;
    if (entry && raw.targetId) {
      this.targets.set(raw.targetId, entry);
      entry.targets.add(raw.targetId);
    }
    if (entry?.external) return { ...raw, routeScoped: true };
    let origin = "about:blank";
    let resumeAuthorization = false;
    try {
      const url = new URL(raw.url);
      if (["https:", "http:"].includes(url.protocol)) origin = url.origin;
      resumeAuthorization = Boolean(entry?.authorization && entry.authorization.targetId === raw.targetId &&
        ["https://claude.ai", "https://claude.com"].includes(origin) &&
        /^\/(?:cai\/)?(?:new\/?)?$/.test(url.pathname));
    } catch {}
    return { ...raw, login: true, resumeAuthorization, incognito: entry?.private ?? previous?.incognito, url: origin, title: "账号授权" };
  }

  async open(login, address, activate, { private: privateLogin = true, route, account, language, external = false } = {}) {
    if (typeof login !== "string" || !/^[a-f0-9-]{16,64}$/.test(login)) throw new Error("登录任务无效");
    const url = new URL(address);
    // Reuse the regular browser for the default route. A bound account can
    // restore only the selected account's cookies.
    const key = account || route;
    if (key && !/^[a-f0-9]{24}$/.test(key)) throw new Error("授权账号无效");
    if (route && !/^[a-f0-9]{24}$/.test(route)) throw new Error("账号出口无效");
    const allowed = external && key ? ["http:", "https:"].includes(url.protocol) :
      url.protocol === "https:" && !url.port && (official.has(url.hostname) || isClaudeSignIn(address, true));
    if (!allowed || url.username || url.password) throw new Error("仅可打开官方登录地址");
    if (url.protocol === "https:" && !url.port) await registerAccountCallback(route, url);
    const preferredLanguage = key && canonicalLoginLanguage(language);
    let stage = "finish-previous";
    let profile, proxy, createdProfile = false;
    const profileKey = key ? (route || "shared") + ":" + key : "";
    try {
      await this.finish(login);
      profile = !privateLogin && profileKey ? this.accountProfiles.get(profileKey) : undefined;
      if (!profile && (privateLogin || profileKey)) {
        if (route) {
          stage = "account-proxy";
          proxy = await accountProxy(route);
        }
        stage = "create-context";
        const { browserContextId } = await this.cdp("Target.createBrowserContext", { disposeOnDetach: true, ...proxy?.options }, undefined, this.commandTimeout);
        profile = { browserContextId, proxy, users: 0 };
        createdProfile = true;
        if (!privateLogin && key) {
          stage = "load-cookies";
          const cookies = await this.cookies.load(key);
          if (cookies.length) await this.cdp("Storage.setCookies", { browserContextId, cookies }, undefined, this.commandTimeout);
        }
        if (!privateLogin && profileKey) this.accountProfiles.set(profileKey, profile);
      }
      if (profile) profile.users++;
      const entry = { login, key, profileKey, external, private: privateLogin, profile, targets: new Set() };
      this.logins.set(login, entry);
      if (privateLogin) this.contexts.set(profile.browserContextId, entry);
      if (!external) {
        entry.expiry = setTimeout(() => this.finish(login).catch(() => {}), 15 * 60_000);
        entry.expiry.unref();
      }
      const context = profile ? { browserContextId: profile.browserContextId } : {};
      stage = "create-target";
      const { targetId } = await this.cdp("Target.createTarget", { ...context, url: "about:blank", newWindow: true, windowState: "fullscreen" }, undefined, this.commandTimeout);
      // Keep the original request only in this live browser session. The host
      // receives a button state and never receives the OAuth query string.
      if (!external && official.has(url.hostname) && /^\/(?:cai\/)?oauth\/authorize\/?$/.test(url.pathname) && url.search) {
        entry.authorization = { url: url.href, targetId };
      }
      entry.targets.add(targetId);
      this.targets.set(targetId, entry);
      stage = "activate-target";
      const sessionId = await activate({ targetId, ...context, type: "page", url: url.href });
      if (preferredLanguage) {
        stage = "account-language";
        await this.setLanguage(sessionId, preferredLanguage);
      }
      stage = "navigate";
      await this.navigate(url.href, sessionId);
      return { id: targetId, incognito: privateLogin };
    } catch (error) {
      console.error(`Login browser open failed (stage=${stage}): ${formatCDPDiagnostic(error)}`);
      if (this.logins.has(login)) {
        await this.finish(login).catch(() => {});
      } else if (createdProfile && profile) {
        if (!privateLogin && profileKey && this.accountProfiles.get(profileKey) === profile) {
          this.accountProfiles.delete(profileKey);
        }
        await this.cdp("Target.disposeBrowserContext", { browserContextId: profile.browserContextId }).catch(() => {});
        proxy?.close();
      } else {
        proxy?.close();
      }
      throw new Error("授权页面未能打开");
    }
  }

  async setLanguage(sessionId, language) {
    await this.cdp("Network.enable", {}, sessionId, this.commandTimeout);
    await this.cdp("Network.setExtraHTTPHeaders", { headers: { "Accept-Language": language } }, sessionId, this.commandTimeout);
  }

  async openMailLink(address, activate, { route, account, language } = {}) {
    if (typeof account !== "string" || !/^[a-f0-9]{24}$/.test(account)) throw new Error("授权账号无效");
    if (route !== undefined && route !== "" && (typeof route !== "string" || !/^[a-f0-9]{24}$/.test(route))) throw new Error("账号出口无效");
    const preferredLanguage = canonicalLoginLanguage(language);
    const url = new URL(address);
    if (!["http:", "https:"].includes(url.protocol) || url.username || url.password) throw new Error("邮件链接无效");
    const signIn = isClaudeSignIn(url.href, true);
    if ((url.protocol !== "https:" || url.port) && isClaudeSignIn("https://" + url.hostname + url.pathname, true)) {
      throw new Error("官方登录地址无效");
    }
    const profileKey = (route || "shared") + ":" + account;
    const entries = signIn ? [...this.logins.values()].reverse().filter(e => !e.external && e.key === account) : [];
    const matching = entries.filter(e => e.profileKey === profileKey);
    const entry = matching.find(e => e.authorization) || matching[0];
    if (!entry) {
      if (entries.length) throw new Error("账号出口已更改，请重新开始授权");
      const tab = await this.open(randomUUID(), url.href, activate, { private: false, route, account, language: preferredLanguage, external: !signIn });
      return { ...tab, login: signIn, ...(signIn ? { title: "账号授权" } : {}) };
    }

    const { browserContextId } = entry.profile;
    const { targetInfos } = await this.cdp("Target.getTargets", {}, undefined, this.commandTimeout);
    const live = new Set(targetInfos.filter(t => t.type === "page" && t.browserContextId === browserContextId).map(t => t.targetId));
    let id = entry.authorization?.targetId;
    if (!entry.targets.has(id) || !live.has(id)) id = [...entry.targets].find(target => live.has(target));
    if (!id) {
      const created = await this.cdp("Target.createTarget", { url: "about:blank", browserContextId, newWindow: true, windowState: "fullscreen" }, undefined, this.commandTimeout);
      id = created.targetId;
      entry.targets.add(id);
      this.targets.set(id, entry);
    }
    if (entry.authorization) entry.authorization.targetId = id;
    const sessionId = await activate({ targetId: id, browserContextId, type: "page", url: url.origin });
    if (preferredLanguage) await this.setLanguage(sessionId, preferredLanguage);
    const navigation = await this.navigate(url.href, sessionId);
    if (navigation?.errorText) throw new Error("授权页面未能打开");
    return { id, incognito: Boolean(entry.private), login: true, title: "账号授权" };
  }

  async navigate(url, sessionId) {
    // Page.navigate waits for response headers/commit, which on a slow proxy
    // can exceed a short command timeout. Once the prepared tab is active and
    // navigation has been dispatched, wait briefly for immediate CDP errors
    // without destroying the tab if the remote server is still responding.
    const navigation = Promise.resolve(this.cdp("Page.navigate", { url }, sessionId, this.navigateTimeout)).then(async result => {
      // The window manager can finish mapping a new context after activation.
      // Reconcile the current selection even if navigation outlives our wait.
      if (!result?.errorText) await this.syncVisibility?.();
      return result;
    });
    let deferred = false;
    let waitTimer, result;
    try {
      result = await Promise.race([
        navigation,
        new Promise(resolve => {
          waitTimer = setTimeout(() => {
            deferred = true;
            resolve();
          }, this.navigateWait);
          waitTimer.unref?.();
        }),
      ]);
    } finally {
      clearTimeout(waitTimer);
    }
    if (deferred) {
      void navigation.catch(error => {
        console.error(`Login browser navigation failed after handoff (stage=navigate): ${formatCDPDiagnostic(error)}`);
      });
    }
    return result;
  }

  async resumeAuthorization(id, session) {
    const request = this.targets.get(id)?.authorization;
    if (!request || request.targetId !== id) throw new Error("授权页面已关闭");
    const result = await this.navigate(request.url, await session(id));
    if (result?.errorText) throw new Error("授权页面未能打开");
  }

  async targetClosed(id) {
    const entry = this.targets.get(id);
    if (!entry) return;
    this.targets.delete(id);
    entry.targets.delete(id);
    if (!entry.targets.size) await this.finish(entry.login);
  }

  async finish(login) {
    const entry = this.logins.get(login);
    if (!entry) return;
    this.logins.delete(login);
    clearTimeout(entry.expiry);
    const profile = entry.profile;
    const dispose = profile && --profile.users === 0;
    if (dispose) {
      this.contexts.delete(profile.browserContextId);
      if (this.accountProfiles.get(entry.profileKey) === profile) this.accountProfiles.delete(entry.profileKey);
    }
    for (const id of entry.targets) this.targets.delete(id);
    try {
      if (profile && !entry.private) {
        const {cookies} = await this.cdp("Storage.getCookies", {browserContextId:profile.browserContextId});
        await this.cookies.save(entry.key,cookies.filter(cookie=>!cookie.partitionKeyOpaque).map(cookie=>{
          const {size,session,partitionKeyOpaque,...params} = cookie;
          if (session) delete params.expires;
          if (!cookie.domain.startsWith(".")) {
            // Setting only a domain can widen a host-only cookie to subdomains.
            params.url = (cookie.secure ? "https://" : "http://") + cookie.domain + "/";
            delete params.domain;
          }
          return params;
        }));
      }
    } finally {
      if (dispose) {
        try { await this.cdp("Target.disposeBrowserContext", {browserContextId:profile.browserContextId}); }
        finally { profile.proxy?.close(); }
      } else await Promise.all([...entry.targets].map(targetId=>this.cdp("Target.closeTarget", {targetId}).catch(()=>{})));
    }
  }

  async shutdown() {
    for (const login of [...this.logins.keys()]) await this.finish(login);
  }
}
