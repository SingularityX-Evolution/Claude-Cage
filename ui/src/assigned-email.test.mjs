import test from "node:test";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { parseHTML } from "linkedom";
import React, { act } from "react";
import { createRoot } from "react-dom/client";
import { createServer } from "vite";
import {
  copyAssignedEmail,
  copyTextWithFallback,
  pasteAssignedEmail,
  resolveAccountAssignedEmail,
  resolveBrowserAssignedEmail,
} from "./assigned-email.mjs";

test("assigned email resolution supports direct tab fields, account lookup and single-account login fallback", () => {
  assert.equal(resolveAccountAssignedEmail({ assignedEmail: " wang.hao@nadiguamusang.com " }), "wang.hao@nadiguamusang.com");
  assert.equal(resolveAccountAssignedEmail({ assigned_email: "alice@example.com" }), "alice@example.com");
  assert.equal(resolveAccountAssignedEmail({ email: "runtime@example.com" }), "");

  const accounts = [
    { id: "acc-1", email: "", status: "signed_out", assignedEmail: "wang.hao@nadiguamusang.com" },
  ];
  assert.equal(resolveBrowserAssignedEmail({ id: "t1", login: true, assignedEmail: "direct@example.com" }, accounts), "direct@example.com");
  assert.equal(resolveBrowserAssignedEmail({ id: "t1", login: true, accountId: "acc-1" }, accounts), "wang.hao@nadiguamusang.com");
  assert.equal(resolveBrowserAssignedEmail({ id: "t1", login: true }, accounts), "wang.hao@nadiguamusang.com");
  // Multiple distinct accounts never guess on a login tab without accountId.
  const multi = [
    { id: "acc-1", assignedEmail: "a@example.com" },
    { id: "acc-2", assignedEmail: "b@example.com" },
  ];
  assert.equal(resolveBrowserAssignedEmail({ id: "t1", login: true }, multi), "");
  assert.equal(resolveBrowserAssignedEmail({ id: "t1", login: false }, accounts), "");
});

test("copyAssignedEmail writes host clipboard, syncs guest X11 clipboard and refocuses remote canvas", async () => {
  const calls = [];
  const res = await copyAssignedEmail({
    email: "wang.hao@nadiguamusang.com",
    writeHost: async (text) => { calls.push(["host", text]); },
    syncGuestClipboard: (text) => { calls.push(["guest", text]); return true; },
    syncHostClipboard: async () => { calls.push(["sync"]); },
    focusRemote: () => { calls.push(["focus"]); },
  });
  assert.deepEqual(res, { hostCopied: true, guestSynced: true });
  assert.deepEqual(calls, [
    ["host", "wang.hao@nadiguamusang.com"],
    ["guest", "wang.hao@nadiguamusang.com"],
    ["sync"],
    ["focus"],
  ]);
});

test("copyTextWithFallback falls back to navigator.clipboard and execCommand", async () => {
  const written = [];
  const ok1 = await copyTextWithFallback("a@b.com", {
    writeClipboardFn: async () => { throw new Error("native unavailable"); },
    nav: { clipboard: { writeText: async (t) => { written.push(t); } } },
  });
  assert.equal(ok1, true);
  assert.deepEqual(written, ["a@b.com"]);

  let execCalled = false;
  const appended = [];
  const ok2 = await copyTextWithFallback("c@d.com", {
    writeClipboardFn: async () => { throw new Error("fail"); },
    nav: {},
    doc: {
      createElement: () => ({
        style: {},
        setAttribute() {},
        focus() {},
        select() {},
        remove() { appended.pop(); },
      }),
      body: { appendChild(el) { appended.push(el); } },
      execCommand(cmd) { execCalled = cmd === "copy"; return true; },
    },
  });
  assert.equal(ok2, true);
  assert.equal(execCalled, true);
  assert.equal(appended.length, 0);
});

test("pasteAssignedEmail invokes native VNC/X11 paste without CDP", async () => {
  const calls = [];
  const ok = await pasteAssignedEmail({
    email: "wang.hao@nadiguamusang.com",
    writeHost: async (text) => { calls.push(["host", text]); },
    syncHostClipboard: async () => { calls.push(["sync"]); },
    pasteNative: async (text) => { calls.push(["pasteNative", text]); return true; },
  });
  assert.equal(ok, true);
  assert.deepEqual(calls, [
    ["host", "wang.hao@nadiguamusang.com"],
    ["sync"],
    ["pasteNative", "wang.hao@nadiguamusang.com"],
  ]);
});

test("unlogged account card and browser incognito banner render assignedEmail with copy and paste actions", async (t) => {
  const { window } = parseHTML("<html><body><div id='root'></div></body></html>");
  Object.assign(globalThis, {
    window,
    Event: window.Event,
    document: window.document,
    HTMLElement: window.HTMLElement,
    MutationObserver: window.MutationObserver || class { observe() {} disconnect() {} },
    location: new URL("http://localhost/"),
    IS_REACT_ACT_ENVIRONMENT: true,
  });
  window.location = globalThis.location;
  const vite = await createServer({
    root: fileURLToPath(new URL("../", import.meta.url)), configFile: false, appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
  });
  t.after(() => vite.close());
  const { AssignedEmailRow, ClaudeAccountsPanel } = await vite.ssrLoadModule("/src/claude-accounts.jsx");
  const { AssignedEmailBanner } = await vite.ssrLoadModule("/src/pane-headers.jsx");

  const element = document.querySelector("#root");
  const root = createRoot(element);
  t.after(() => act(() => root.unmount()));

  // 1. Unlogged managed account card shows assignedEmail and copy button.
  const store = {
    accounts: [
      {
        id: "c1e6fa5168defecc13194e30",
        number: 1,
        label: "Pilot",
        source: "managed",
        enabled: true,
        status: "signed_out",
        email: "",
        assignedEmail: "wang.hao@nadiguamusang.com",
        code_unlinked: true,
      },
    ],
    scheduling: { mode: "balanced", switch_policy: "ask" },
    load: async () => {},
  };
  await act(() => root.render(React.createElement(ClaudeAccountsPanel, {
    proxySources: [],
    desktopNetwork: false,
    store,
    running: true,
    environmentBusy: false,
    tabs: [],
    login: async () => {},
    enrollmentID: "",
    cancelLogin: async () => {},
    openAccountBrowser: async () => false,
    onConfirm: async () => true,
    onLoginTab: async () => {},
    onStatus: () => {},
    terminalVisible: false,
  })));
  assert.match(element.textContent, /分配登录邮箱/);
  assert.match(element.textContent, /wang\.hao@nadiguamusang\.com/);
  assert.match(element.textContent, /仅限使用此邮箱登录/);
  assert.ok(element.querySelector(".claude-assigned-email-copy"), "account card should render copy button");

  // 2. AssignedEmailRow copy button toggles to 已复制.
  const rowCopies = [];
  await act(() => root.render(React.createElement(AssignedEmailRow, {
    email: "wang.hao@nadiguamusang.com",
    onCopy: async (email) => { rowCopies.push(email); return true; },
  })));
  await act(async () => { element.querySelector(".claude-assigned-email-copy").click(); });
  assert.deepEqual(rowCopies, ["wang.hao@nadiguamusang.com"]);
  assert.match(element.textContent, /已复制/);

  // 3. Browser Tab AssignedEmailBanner renders copy + paste buttons and triggers both.
  const bannerEvents = [];
  await act(() => root.render(React.createElement(AssignedEmailBanner, {
    email: "wang.hao@nadiguamusang.com",
    ready: true,
    busy: false,
    onCopy: async (email) => { bannerEvents.push(["copy", email]); return true; },
    onPaste: async (email) => { bannerEvents.push(["paste", email]); return true; },
  })));
  assert.match(element.textContent, /分配登录邮箱/);
  assert.match(element.textContent, /wang\.hao@nadiguamusang\.com/);
  assert.match(element.textContent, /仅限使用此邮箱登录/);
  const buttons = [...element.querySelectorAll(".browser-assigned-email-btn")];
  assert.equal(buttons.length, 2);
  assert.match(buttons[0].textContent, /复制邮箱/);
  assert.match(buttons[1].textContent, /填入输入框/);

  await act(async () => { buttons[0].click(); });
  assert.match(buttons[0].textContent, /已复制/);
  await act(async () => { buttons[1].click(); });
  assert.match(buttons[1].textContent, /已粘贴/);
  assert.deepEqual(bannerEvents, [
    ["copy", "wang.hao@nadiguamusang.com"],
    ["paste", "wang.hao@nadiguamusang.com"],
  ]);
});

test("clipboard failure never sends a fallback paste", async () => {
  for (const failure of ["host", "sync", "vnc"]) {
    let nativeCalls = 0;
    const ok = await pasteAssignedEmail({
      email: "test@example.com",
      writeHost: () => { if (failure === "host") throw Error("copy failed"); },
      syncHostClipboard: () => failure !== "sync",
      pasteNative: () => { nativeCalls++; throw Error("VNC unavailable"); },
    });
    assert.equal(ok, false);
    assert.equal(nativeCalls, failure === "vnc" ? 1 : 0);
  }
});

test("explicit host refusal stops copy and paste without fallback or guest actions", async () => {
  const email = "test@example.com";
  const writeHost = async () => false;
  let calls = 0;
  const unexpected = () => { calls++; return true; };
  assert.equal(await copyTextWithFallback(email, {
    writeClipboardFn: writeHost, nav: { clipboard: { writeText: unexpected } },
  }), false);
  assert.deepEqual(await copyAssignedEmail({
    email, writeHost, syncHostClipboard: unexpected, syncGuestClipboard: unexpected,
  }), { hostCopied: false, guestSynced: false });
  assert.equal(await pasteAssignedEmail({
    email, writeHost, syncHostClipboard: unexpected, pasteNative: unexpected,
  }), false);
  assert.equal(calls, 0);
});

test("DesktopPane keeps the assigned email in its header and binds X11 actions to the verified connection", async t => {
  const { window } = parseHTML("<html><body><div id='root'></div></body></html>");
  const calls = [];
  let client, hostOK = true, guestOK = true, verified = false;
  class DesktopRFB extends window.EventTarget {
    constructor() { super(); client = this; }
    focus() { calls.push("focus"); }
    clipboardPasteFrom(value) { calls.push(["clipboard", value]); return guestOK; }
    cagePasteText(value) { calls.push(["paste", value]); return guestOK; }
    disconnect() {}
    sendKey() {}
  }
  Object.assign(globalThis, {
    window, Event: window.Event, document: window.document, location: new URL("http://localhost/"),
    IS_REACT_ACT_ENVIRONMENT: true, DesktopRFB,
  });
  window.location = globalThis.location;
  Object.defineProperty(globalThis, "navigator", { configurable: true,
    value: { userAgent: "fixture", platform: "MacIntel", clipboard: { writeText: async value => { calls.push(["host", value]); return hostOK; } } } });
  const vite = await createServer({
    root: fileURLToPath(new URL("../", import.meta.url)), configFile: false, appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
    plugins: [{
      name: "desktop-fixture", enforce: "pre",
      resolveId(id) {
        if (id.endsWith("/novnc/core/rfb.js")) return "\0desktop-rfb";
        if (id === "./remote-input") return "\0desktop-input";
        if (id === "./remote-display.mjs") return "\0desktop-display";
      },
      load(id) {
        if (id === "\0desktop-rfb") return "export default globalThis.DesktopRFB";
        if (id === "\0desktop-input") return "export const installRemoteInput = () => ({dispose() {}})";
        if (id === "\0desktop-display") return "export const followDisplaySize = () => ({dispose() {}})";
      },
    }],
  });
  t.after(() => vite.close());
  const { DesktopPane } = await vite.ssrLoadModule("/src/account-desktops.jsx");
  const { setClientContext } = await vite.ssrLoadModule("/src/client-context.mjs");
  setClientContext({ mode: "local", connection_id: "local" });
  const email = "assigned@example.test";
  t.mock.method(globalThis, "fetch", async path => {
    assert.equal(path, "/api/desktop-instances/pilot/vnc-credentials");
    return Response.json({ isolation_verified: verified, assignedEmail: email });
  });
  const element = document.querySelector("#root");
  const root = createRoot(element);
  t.after(() => act(() => root.unmount()));
  const render = generation => act(() => root.render(React.createElement(DesktopPane, {
    account: { id: "pilot", label: "Pilot", assignedEmail: email, generation },
    focused: true, visible: true, claudeDesktop: true, onControl() {}, close() {},
  })));
  await render(1);
  const header = element.querySelector("header");
  assert.match(header.textContent, /Pilot.*分配登录邮箱.*assigned@example.test.*仅限使用此邮箱登录.*复制邮箱.*填入输入框.*关闭实例/);
  const copy = header.querySelector('[aria-label="复制邮箱"]');
  const fill = header.querySelector('[aria-label="填入输入框"]');
  assert.equal(fill.disabled, true);
  await act(async () => { copy.click(); });
  assert.deepEqual(calls.splice(0), [["host", email]]);
  await act(() => client.dispatchEvent(new window.Event("connect")));
  assert.equal(fill.disabled, true);
  calls.length = 0;
  await act(async () => { copy.click(); });
  assert.deepEqual(calls.splice(0), [["host", email]]);
  verified = true;
  await render(2);
  assert.equal(fill.disabled, true);
  await act(() => client.dispatchEvent(new window.Event("connect")));
  assert.equal(fill.disabled, false);
  calls.length = 0;
  await act(async () => { copy.click(); });
  assert.deepEqual(calls.splice(0), [["host", email], ["clipboard", email], "focus"]);
  await act(async () => { fill.click(); });
  assert.deepEqual(calls.splice(0), [["host", email], "focus", ["paste", email]]);
  hostOK = false;
  await act(async () => { fill.click(); });
  assert.deepEqual(calls.splice(0), [["host", email]]);
  assert.match(element.textContent, /粘贴未完成/);
  hostOK = true;
  guestOK = false;
  await act(async () => { copy.click(); });
  assert.match(element.textContent, /复制未完成/);
  await act(() => client.dispatchEvent(new window.Event("disconnect")));
  assert.equal(fill.disabled, true);
});
