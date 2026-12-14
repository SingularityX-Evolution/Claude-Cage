import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import { fileURLToPath } from "node:url";
import { parseHTML } from "linkedom";
import React, { act } from "react";
import { createRoot } from "react-dom/client";
import { createServer } from "vite";
import {
  extractMailPrimaryLoginLink,
  formatRemaining,
  isClaudeLoginMessage,
  isPlainWebLink,
  mailMessagePath,
  mailOpenLinkPath,
  mailOriginalNotice,
  mailOriginalTone,
  mailRemainingLabel,
  mailStatusLabel,
  mailStatusNotice,
  mailStatusTone,
  mailSyncPath,
  mailSyncStatusLabel,
  mailSyncStatusTone,
  mailTaskPath,
  messageLinkTarget,
} from "./mail.mjs";

test("mail task states keep received folder, timeout and service errors distinct", () => {
  assert.equal(mailStatusLabel(null), "尚未建立任务");
  assert.equal(mailStatusLabel({ status: "pending" }), "等待验证邮件");
  assert.equal(mailStatusLabel({ status: "mail_received", folder: "INBOX" }), "已收到验证邮件（收件箱）");
  assert.equal(mailStatusLabel({ status: "mail_received", folder: "SPAM" }), "已收到验证邮件（垃圾邮件）");
  assert.equal(mailStatusLabel({ status: "expired" }), "已超时");
  assert.equal(mailStatusLabel({ status: "pending", countdown_ended: true }), "倒计时结束，等待服务端确认");
  assert.equal(mailStatusTone({ status: "mail_received" }), "received");
  assert.equal(mailStatusTone({ status: "pending", countdown_ended: true }), "pending");
  assert.equal(mailStatusTone({ status: "pending", error_kind: "unauthorized" }), "error");
  assert.equal(mailStatusNotice({ status: "expired", timeout_message: "五分钟内未检测到验证邮件" }), "五分钟内未检测到验证邮件");
  assert.equal(mailStatusNotice({ status: "pending", error: "邮件服务暂时不可用，将自动重试" }), "邮件服务暂时不可用，将自动重试");
  assert.match(mailStatusNotice({ status: "mail_received", original_synced: true }), /官方客户端/);
  assert.match(mailStatusNotice({ status: "mail_received" }), /正在自动同步正文/);
  assert.equal(mailStatusNotice({ status: "mail_received", original_error: "邮件服务拒绝读取原件；需要为集中 Gmail 授予 gmail.readonly 权限" }), "邮件服务拒绝读取原件；需要为集中 Gmail 授予 gmail.readonly 权限");
  assert.match(mailStatusNotice({ status: "pending", countdown_ended: true }), /服务端/);
  assert.equal(mailRemainingLabel({ status: "pending", remaining_ms: 300000 }), "剩余 5 分 0 秒");
  assert.equal(mailRemainingLabel({ status: "pending", remaining_ms: 0, countdown_ended: true }), "倒计时结束");
  assert.equal(mailRemainingLabel({ status: "mail_received", folder: "INBOX", remaining_ms: 0, countdown_ended: true }), "");
});

test("mail original sync state is distinct from arrival state", () => {
  assert.equal(mailOriginalNotice(null), "");
  assert.equal(mailOriginalNotice({ status: "pending" }), "");
  assert.equal(mailOriginalNotice({ status: "mail_received" }), "正在自动同步邮件正文");
  assert.equal(mailOriginalNotice({ status: "mail_received", original_synced: true }), "邮件正文已自动同步");
  assert.equal(mailOriginalTone({ status: "mail_received", original_synced: true }), "received");
  assert.equal(mailOriginalTone({ status: "mail_received", original_error: "x" }), "error");
  assert.equal(mailOriginalTone({ status: "mail_received" }), "pending");
});

test("remaining time is rounded up and never negative", () => {
  assert.equal(formatRemaining(300000), "剩余 5 分 0 秒");
  assert.equal(formatRemaining(61000), "剩余 1 分 1 秒");
  assert.equal(formatRemaining(999), "剩余 1 秒");
  assert.equal(formatRemaining(0), "已超时");
  assert.equal(formatRemaining(-50), "已超时");
});

test("mail endpoints encode account and message identifiers", () => {
  assert.equal(mailTaskPath("abc/def"), "/mail/accounts/abc%2Fdef/tasks");
  assert.equal(mailSyncPath("abc/def"), "/mail/accounts/abc%2Fdef/sync");
  assert.equal(mailMessagePath("a b", "m/1"), "/mail/accounts/a%20b/messages/m%2F1");
  assert.equal(mailOpenLinkPath("a", "m"), "/mail/accounts/a/messages/m/open-link");
});

test("only ordinary web links reach the click handler", () => {
  assert.equal(isPlainWebLink("https://example.com/cage-pilot/TEST-0001"), true);
  assert.equal(isPlainWebLink("http://example.com/"), true);
  for (const value of [
    "javascript:alert(1)",
    "file:///etc/passwd",
    "data:text/html,hello",
    "https://user:pass@example.com/",
    "https://example.com/a b",
    "",
  ]) {
    assert.equal(isPlainWebLink(value), false, value);
  }
});

test("link extraction only returns anchors marked by the sanitizer", () => {
  const anchor = {
    getAttribute: (name) => (name === "href" ? "https://example.com/" : null),
  };
  const event = { target: { closest: (selector) => (selector === "a[data-mail-link]" ? anchor : null) } };
  assert.equal(messageLinkTarget(event), "https://example.com/");
  const fixture = "https://claude.ai/magic-link#fixture";
  anchor.getAttribute = name => ({ href: "#", "data-mail-url": fixture })[name];
  assert.equal(messageLinkTarget(event), fixture);
  assert.equal(messageLinkTarget({ target: { closest: () => null } }), "");
});

test("Claude login email classifier and primary link extractor prioritize official login links", () => {
  assert.equal(isClaudeLoginMessage({
    from: { name: "Anthropic", address: "no-reply@mail.anthropic.com" },
    subject: "Your secure link to Claude is here | 2026-12-14 14:36:03",
    preview: "Sign in to Claude Click the button below",
  }), true);
  assert.equal(isClaudeLoginMessage({
    from: { name: "Notion Team", address: "team@makenotion.com" },
    subject: "Perfect meeting memory",
    preview: "Book your free consultant call (https://www.notion.so/?utm_campaign=very-long-url)",
  }), false);

  const link = extractMailPrimaryLoginLink(
    `<a data-mail-link data-mail-url="https://example.com/help" href="#">Help</a>` +
    `<a data-mail-link data-mail-url="https://claude.ai/magic-link#secret-token" href="#">Sign in to Claude</a>`,
  );
  assert.equal(link?.url, "https://claude.ai/magic-link#secret-token");
  assert.equal(link?.host, "claude.ai");
  assert.equal(link?.official, true);
});

test("clicking a message link opens the returned browser tab or assigned employee desktop", async t => {
  const { window } = parseHTML("<html><body><div id='root'></div></body></html>");
  Object.assign(globalThis, {
    window, Event: window.Event, document: window.document, location: new URL("http://localhost/"),
    IS_REACT_ACT_ENVIRONMENT: true,
  });
  window.location = globalThis.location;
  const vite = await createServer({
    root: fileURLToPath(new URL("../", import.meta.url)), configFile: false, appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
  });
  t.after(() => vite.close());
  const { MailPanel } = await vite.ssrLoadModule("/src/mail.jsx");
  const { setClientContext } = await vite.ssrLoadModule("/src/client-context.mjs");
  setClientContext({ mode: "local", connection_id: "local" });
  const address = "https://claude.ai/magic-link#fixture";
  const tab = { id: "native", kind: "web", login: true, incognito: false, title: "账号授权" };
  let result = { opened: true, tab };
  const opened = [];
  t.mock.method(globalThis, "fetch", async (path, options) => {
    if (path === "/api/mail") return Response.json({ accounts: [
      { account_id: "assigned", messages: [{ id: "letter", subject: "Verification" }] },
    ] });
    if (path === "/api/mail/accounts/assigned/messages/letter") return Response.json({
      id: "letter", body_html: `<a data-mail-link data-mail-url="${address}" href="#">Sign in</a>`,
    });
    assert.equal(path, "/api/mail/accounts/assigned/messages/letter/open-link");
    assert.deepEqual(JSON.parse(options.body), { url: address });
    return Response.json(result);
  });
  const element = document.querySelector("#root");
  const root = createRoot(element);
  t.after(() => act(() => root.unmount()));
  await act(() => root.render(React.createElement(MailPanel, {
    onOpenTab: value => opened.push(["tab", value]),
    onOpenDesktop: id => opened.push(["desktop", id]),
  })));
  await act(() => element.querySelector(".mail-message-subject").click());
  const link = element.querySelector("a[data-mail-link]");
  await act(() => link.click());
  result = { opened: true, desktop_instance_id: "assigned" };
  await act(() => link.click());
  assert.deepEqual(opened, [["tab", tab], ["desktop", "assigned"]]);
  // Realtime inbox removes the manual 5-minute watch button.
  assert.equal(element.textContent.includes("等待验证邮件"), false);
});

test("split-pane inbox handles 33+ messages side-by-side, filters Claude login mail, and opens primary login CTA", async t => {
  const { window } = parseHTML("<html><body><div id='root'></div></body></html>");
  Object.assign(globalThis, {
    window, Event: window.Event, document: window.document, location: new URL("http://localhost/"),
    IS_REACT_ACT_ENVIRONMENT: true,
  });
  window.location = globalThis.location;
  const vite = await createServer({
    root: fileURLToPath(new URL("../", import.meta.url)), configFile: false, appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
  });
  t.after(() => vite.close());
  const { MailPanel } = await vite.ssrLoadModule("/src/mail.jsx");
  const { setClientContext } = await vite.ssrLoadModule("/src/client-context.mjs");
  setClientContext({ mode: "local", connection_id: "local" });

  const messages = [];
  for (let i = 0; i < 33; i++) {
    const isClaude = i === 0 || i === 3 || i === 7;
    messages.push({
      id: `msg-${i}`,
      subject: isClaude ? `Your secure link to Claude is here | #${i}` : `Newsletter update #${i}`,
      from: isClaude
        ? { name: "Anthropic", address: "no-reply@mail.anthropic.com" }
        : { name: "Notion Team", address: "team@makenotion.com" },
      date: 1797230000000 - i * 60000,
      preview: isClaude
        ? "Sign in to Claude Click the button below to finish signing in."
        : "https://www.notion.so/?utm_campaign=" + "very_long_segment_".repeat(15),
    });
  }
  const secretMagicUrl = "https://claude.ai/magic-link#sensitive-fragment-do-not-render";
  const openCalls = [];
  t.mock.method(globalThis, "fetch", async (path, options) => {
    if (path === "/api/mail") {
      return Response.json({
        configured: true,
        accounts: [{
          account_id: "pilot-1",
          label: "Pilot",
          mailbox: "wang.hao@nadiguamusang.com",
          sync_status: "connected",
          last_sync_at: 1797230000000,
          messages,
        }],
      });
    }
    const detailMatch = path.match(/^\/api\/mail\/accounts\/pilot-1\/messages\/(msg-\d+)$/);
    if (detailMatch) {
      const id = detailMatch[1];
      const isZero = id === "msg-0";
      return Response.json({
        id,
        subject: isZero ? "Your secure link to Claude is here | #0" : `Body for ${id}`,
        from: { name: isZero ? "Anthropic" : "Notion Team", address: isZero ? "no-reply@mail.anthropic.com" : "team@makenotion.com" },
        to: [{ address: "wang.hao@nadiguamusang.com" }],
        date: 1797230000000,
        body_html: isZero
          ? `<p>Sign in to Claude</p><a data-mail-link data-mail-url="${secretMagicUrl}" href="#">Sign in</a>`
          : `<p>Detailed body for ${id}</p>`,
      });
    }
    if (path === "/api/mail/accounts/pilot-1/messages/msg-0/open-link") {
      openCalls.push(JSON.parse(options.body));
      return Response.json({ opened: true, tab: { id: "tab-1", kind: "web", login: true } });
    }
    throw new Error(`unexpected fetch: ${path}`);
  });

  const element = document.querySelector("#root");
  const root = createRoot(element);
  t.after(() => act(() => root.unmount()));
  await act(() => root.render(React.createElement(MailPanel, {})));

  // 1. Single-account mode omits the redundant account switcher and shows mailbox once in topbar.
  assert.equal(element.querySelector(".mail-account-switcher"), null);
  assert.equal(element.querySelectorAll(".mail-mailbox-pill-value").length, 1);

  // 2. Side-by-side split pane renders both left list (33 items) and right detail pane simultaneously.
  const split = element.querySelector(".mail-split");
  assert.ok(split, "expected .mail-split container");
  const listPane = split.querySelector(".mail-list-pane");
  const detailPane = split.querySelector(".mail-detail-pane");
  assert.ok(listPane && detailPane, "expected both list and detail panes inside .mail-split");
  assert.equal(listPane.querySelectorAll("button.mail-message-row").length, 33);

  // 3. Newest message (msg-0) is auto-selected on open, showing pinned primary login button without exposing #fragment.
  assert.match(detailPane.textContent, /Your secure link to Claude is here \| #0/);
  assert.equal(detailPane.textContent.includes("sensitive-fragment-do-not-render"), false);
  const openBtn = detailPane.querySelector("button.mail-open-login-button");
  assert.ok(openBtn, "expected pinned primary open login link button");
  await act(() => openBtn.click());
  assert.deepEqual(openCalls, [{ url: secretMagicUrl }]);

  // 4. Clicking another message immediately swaps detail in place and resets detailPane.scrollTop to 0.
  detailPane.scrollTop = 240;
  const rows = listPane.querySelectorAll("button.mail-message-row");
  await act(() => rows[1].click());
  assert.equal(detailPane.scrollTop, 0);
  assert.match(detailPane.textContent, /Detailed body for msg-1/);

  // 5. Quick filter switches to Claude login emails only (3 items), then back to All (33 items).
  const filterTabs = listPane.querySelectorAll("button.mail-filter-tab");
  assert.equal(filterTabs.length, 2);
  await act(() => filterTabs[1].click());
  assert.equal(listPane.querySelectorAll("button.mail-message-row").length, 3);
  await act(() => filterTabs[0].click());
  assert.equal(listPane.querySelectorAll("button.mail-message-row").length, 33);
});

test("mail.css enforces left-aligned button reset, overflow clipping, and viewport-locked split pane", () => {
  const css = fs.readFileSync(fileURLToPath(new URL("./mail.css", import.meta.url)), "utf8");
  assert.match(css, /\.management-content:has\(>\s*\.mail-panel\)[\s\S]*overflow:\s*hidden/);
  assert.match(css, /\.mail-split\s*\{[\s\S]*display:\s*flex[\s\S]*min-height:\s*0/);
  assert.match(css, /button\.mail-message-row\s*\{[\s\S]*appearance:\s*none[\s\S]*align-items:\s*stretch[\s\S]*text-align:\s*left[\s\S]*overflow:\s*hidden/);
  assert.match(css, /\.mail-message-subject\s*\{[\s\S]*text-align:\s*left[\s\S]*text-overflow:\s*ellipsis[\s\S]*white-space:\s*nowrap/);
  assert.match(css, /\.mail-message-preview\s*\{[\s\S]*-webkit-line-clamp:\s*2[\s\S]*text-align:\s*left[\s\S]*word-break:\s*break-all/);
});

test("realtime mail sync status helpers distinguish connected, retrying and error", () => {
  assert.equal(mailSyncStatusLabel({ sync_status: "connected", mailbox: "a@b.com" }), "实时同步中");
  assert.equal(mailSyncStatusTone({ sync_status: "connected" }), "received");
  assert.equal(mailSyncStatusLabel({ sync_status: "retrying", mailbox: "a@b.com" }), "正在重新连接");
  assert.equal(mailSyncStatusTone({ sync_status: "retrying" }), "pending");
  assert.equal(mailSyncStatusLabel({ sync_status: "error", mailbox: "a@b.com" }), "同步异常");
  assert.equal(mailSyncStatusTone({ sync_status: "error" }), "error");
});

test("MailPanel clears cached list and HTML on inactive polling response and locks SSOGate", async t => {
  const { window } = parseHTML("<html><body><div id='root'></div></body></html>");
  Object.assign(globalThis, {
    window, Event: window.Event, document: window.document, location: new URL("http://localhost/"),
    IS_REACT_ACT_ENVIRONMENT: true,
  });
  window.location = globalThis.location;
  const vite = await createServer({
    root: fileURLToPath(new URL("../", import.meta.url)), configFile: false, appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
  });
  t.after(() => vite.close());
  const { MailPanel } = await vite.ssrLoadModule("/src/mail.jsx");
  const { SSOGate } = await vite.ssrLoadModule("/src/sso.jsx");
  const { setClientContext } = await vite.ssrLoadModule("/src/client-context.mjs");
  setClientContext({ mode: "local", connection_id: "local" });
  let poll, calls = 0, events = 0;
  window.addEventListener("cage-sso-inactive", () => events++);
  const schedule = globalThis.setTimeout;
  t.mock.method(globalThis, "setTimeout", (fn, ms, ...args) => {
    if (ms === 3000) { poll = fn; return; }
    return schedule(fn, ms, ...args);
  });
  t.mock.method(globalThis, "fetch", async path => {
    if (path === "/api/sso/status") return Response.json({
      enabled: true, authenticated: true, employee: { is_admin: true, expires_at: Date.now() / 1000 + 300 },
      claudeActivation: { activated: true },
    });
    if (path === "/api/mail") {
      if (++calls > 1) return Response.json({ code: "claude_account_not_activated", status: "disabled" }, { status: 403 });
      return Response.json({ configured: true, accounts: [{ account_id: "pilot", messages: [{ id: "one", subject: "list-marker" }] }] });
    }
    if (path.endsWith("/messages/one")) return Response.json({ id: "one", body_html: "<p>detail-marker</p>" });
    throw Error("unexpected path");
  });
  const element = document.querySelector("#root");
  const root = createRoot(element);
  t.after(() => act(() => root.unmount()));
  await act(() => root.render(React.createElement(SSOGate, null, React.createElement(MailPanel))));
  assert.match(element.textContent, /list-marker/);
  assert.match(element.textContent, /detail-marker/);
  await act(async () => { await poll(); });
  assert.equal(calls, 2);
  assert.equal(events, 1);
  assert.doesNotMatch(element.textContent, /list-marker|detail-marker/);
  assert.equal(element.querySelector(".mail-split"), null);
  assert.match(element.textContent, /Claude 账号暂未激活，请联系管理员/);
});
