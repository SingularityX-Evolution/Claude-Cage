import test from "node:test";
import assert from "node:assert/strict";
import {
  formatRemaining,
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
