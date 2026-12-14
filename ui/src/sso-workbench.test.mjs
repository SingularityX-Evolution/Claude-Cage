import assert from "node:assert/strict";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { parseHTML } from "linkedom";
import React, { act } from "react";
import { createRoot } from "react-dom/client";
import { createServer } from "vite";

test("employee sign-in pins initial HTTP and desktop WebSocket requests to the local workload", async (t) => {
  const { window } = parseHTML("<html><body><div id='root'></div></body></html>");
  const sockets = [];
  // Capture the noVNC constructor URL without opening a network connection.
  class TestRFB extends EventTarget {
    constructor(_container, url) { super(); sockets.push(url); }
    sendKey() {}
    disconnect() {}
  }
  Object.assign(globalThis, {
    window, Event: window.Event, document: window.document, location: new URL("http://localhost/"), TestRFB,
    IS_REACT_ACT_ENVIRONMENT: true,
  });
  window.location = globalThis.location;
  const vite = await createServer({
    root: fileURLToPath(new URL("../", import.meta.url)), configFile: false, appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
    plugins: [{
      name: "stub-novnc-transport",
      enforce: "pre",
      resolveId(id) {
        if (id.endsWith("/novnc/core/rfb.js")) return "\0test-rfb";
        if (id.endsWith("/novnc/core/input/util.js")) {
          return fileURLToPath(new URL("../vendor/novnc/core/input/util.js", import.meta.url));
        }
      },
      load(id) { if (id === "\0test-rfb") return "export default globalThis.TestRFB"; },
    }],
  });
  t.after(() => vite.close());
  const { SSOGate } = await vite.ssrLoadModule("/src/sso.jsx");
  const { getClientContext } = await vite.ssrLoadModule("/src/client-context.mjs");
  // Warm the lazy import so React's act() also flushes its mount effects.
  await vite.ssrLoadModule("/src/employee-workbench.jsx");

  let status = null;
  const job = { id: "job-1", kind: "desktop-instance-browser", target: "assigned" };
  let outcome = { error: "migration failed" };
  const requests = [];
  t.mock.method(globalThis, "fetch", async (path, { headers }) => {
    if (path === "/api/sso/status") {
      return status ? Response.json(status) : new Response("", { status: 500 });
    }
    requests.push([path, headers["X-Cage-Connection"]]);
    switch (path) {
      case "/api/account": return Response.json({ sso_managed: true, exists: true, unlocked: true, username: "Operator", email: "operator@example.test" });
      case "/api/sso/logout": return Response.json({});
      case "/api/mail": return Response.json({ accounts: [] });
      case "/api/claude-accounts": return Response.json({ accounts: [{ id: "assigned", label: "Assigned", environment: { timezone: "Europe/Paris", language: "fr-FR", proxy_mode: "node", proxy_url: "hidden.invalid" } }] });
      case "/api/claude-account-browsers": return Response.json({ id: "assigned" });
      case "/api/desktop-instances/assigned/browser": return Response.json({ ...job, running: true });
      case "/api/desktop-instances/assigned/jobs/job-1": return Response.json({ ...job, running: false, ...outcome });
      case "/api/desktop-instances/assigned/vnc-credentials": return Response.json({});
      default: throw new Error("unexpected request " + path);
    }
  });
  const element = document.getElementById("root");
  const root = createRoot(element);
  t.after(() => act(() => root.unmount()));
  const child = React.createElement("p", null, "operator workbench");
  const gate = () => React.createElement(SSOGate, null, child);
  await act(() => root.render(gate()));
  assert.ok(element.querySelector('[role="alert"]'));
  assert.deepEqual([...element.querySelectorAll("button")].map(b => b.textContent), ["重新读取登录状态"]);
  assert.doesNotMatch(element.textContent, /operator workbench|Casdoor/);
  assert.equal(requests.length, 0);

  status = { enabled: true, authenticated: true, employee: { is_admin: false, expires_at: Date.now() / 1000 + 100 } };
  await act(() => element.querySelector("button").click());
  assert.deepEqual(requests.map(([path]) => path).sort(), ["/api/claude-accounts", "/api/mail"]);
  await act(() => root.render(gate()));
  assert.match(element.textContent, /Europe\/Paris.*fr-FR.*Clash/);
  assert.doesNotMatch(element.textContent, /hidden\.invalid/);
  const openBrowser = [...element.querySelectorAll("button")].find(b => b.textContent === "打开账号浏览器");
  const wait = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 600)); });
  for (outcome of [{ error: "migration failed" }, { target: "other" }, { id: "replacement" }, { canceled: true }]) {
    await act(() => openBrowser.click());
    assert.match(element.textContent, /正在启动/);
    assert.equal(sockets.length, 0);
    await wait();
    assert.ok(element.querySelector('[role="alert"]'));
    assert.equal(openBrowser.disabled, false);
    assert.ok(element.querySelector('[role="alert"] button'));
    assert.equal(requests.some(([path]) => path.endsWith("/vnc-credentials")), false);
  }
  outcome = {};
  await act(() => openBrowser.click());
  assert.equal(sockets.length, 0);
  await wait();
  assert.ok(element.querySelector(".sso-employee"));
  assert.deepEqual(sockets, ["ws://localhost/api/desktop-instances/assigned/vnc?connection=local"]);
  assert.ok(requests.every(([, connection]) => connection === "local"));

  status = { enabled: true, authenticated: false };
  await act(() => window.dispatchEvent(new window.Event("cage-sso-required")));
  assert.match(element.textContent, /Casdoor/);
  assert.deepEqual(getClientContext(), { mode: "none", connection_id: "" });

  // A cold SSO workload has no desktop-native device session. Its managed
  // account view should enter the workbench directly with the signed-in identity in the regular account menu.
  const { AccountProvider, AccountGate, AccountMenu } = await vite.ssrLoadModule("/src/account.jsx");
  status = { enabled: true, authenticated: true, employee: { is_admin: true, email: "operator@example.test", expires_at: Date.now() / 1000 + 100 } };
  await act(() => root.render(React.createElement(SSOGate, { key: "operator-login" },
    React.createElement(AccountProvider, null, React.createElement(AccountGate, null,
      React.createElement("section", null, "unlocked workspace", React.createElement(AccountMenu, { onSettings() {} })))))));
  assert.match(element.textContent, /unlocked workspace/);
  assert.equal(element.querySelector(".sso-employee"), null);
  const trigger = element.querySelector(".account-menu-root .account-trigger");
  assert.ok(trigger);
  assert.match(trigger.textContent, /Operator.*operator@example\.test/);
  await act(() => trigger.click());
  const items = [...element.querySelectorAll(".account-menu [role=menuitem]")];
  assert.deepEqual(items.map(b => b.textContent.trim()), ["设置", "退出登录"]);
  assert.doesNotMatch(element.textContent, /账户密码|锁定 Cage|创建本地账户|退出本地账户/);
  let redirected;
  window.location.assign = path => { redirected = path; };
  const beforeLogout = requests.length;
  await act(() => items[1].click());
  assert.deepEqual(requests.slice(beforeLogout).map(([path]) => path), ["/api/sso/logout"]);
  assert.equal(redirected, "/");
});


test("each locale preserves timezone, language and proxy in the account summary", async () => {
  const { readdir, readFile } = await import("node:fs/promises");
  const directory = new URL("./locales/", import.meta.url);
  const files = (await readdir(directory)).filter(name => name.endsWith(".json"));
  assert.equal(files.length, 14);
  for (const name of files) {
    const catalog = JSON.parse(await readFile(new URL(name, directory), "utf8"));
    const format = catalog["时区 {0} · 语言 {1} · 代理 {2}"];
    assert.deepEqual(format?.match(/\{\d+\}/g)?.sort(), ["{0}", "{1}", "{2}"], name);
  }
});
