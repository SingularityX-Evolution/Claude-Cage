import { translate } from "./message-catalog.mjs";

export const MAIL_POLL_INTERVAL_MS = 3000;

const syncLabels = {
  connected: "实时同步中",
  syncing: "正在同步历史邮件",
  retrying: "正在重新连接",
  error: "同步异常",
  unassigned: "未分配接收邮箱",
  unconfigured: "未配置邮件服务",
};

export function mailSyncStatusLabel(account) {
  const status = account?.sync_status || "";
  if (syncLabels[status]) return translate(syncLabels[status]);
  return account?.mailbox ? translate("自动收信") : translate("未分配接收邮箱");
}

export function mailSyncStatusTone(account) {
  const status = account?.sync_status || "";
  if (status === "connected") return "received";
  if (status === "error") return "error";
  if (status === "syncing" || status === "retrying") return "pending";
  return "idle";
}

const taskLabels = {
  pending: "等待验证邮件",
  mail_received: "已收到验证邮件",
  expired: "已超时",
  sync_failed: "同步失败",
};

export function mailStatusLabel(task) {
  if (!task) return translate("尚未建立任务");
  if (task.status === "pending" && task.countdown_ended) return translate("倒计时结束，等待服务端确认");
  const base = translate(taskLabels[task.status] || "状态未知");
  if (task.status === "mail_received" && task.folder) {
    return translate("{0}（{1}）", base, task.folder === "SPAM" ? translate("垃圾邮件") : translate("收件箱"));
  }
  return base;
}

export function mailStatusTone(task) {
  if (!task) return "idle";
  if (task.status === "mail_received") return "received";
  if (task.status === "expired" || task.status === "sync_failed" || task.error_kind) return "error";
  return "pending";
}

export function mailStatusNotice(task) {
  if (!task) return "";
  if (task.timeout_message) return task.timeout_message;
  if (task.error) return task.error;
  if (task.status === "pending" && task.countdown_ended) return translate("五分钟窗口已结束，正在向服务端确认最终状态。");
  if (task.status === "mail_received") {
    if (task.original_error) return task.original_error;
    if (!task.original_synced) return translate("邮件已到达，正在自动同步正文…");
    return translate("邮件已到达并已自动同步正文。登录结果请以官方客户端为准。");
  }
  return "";
}

export function mailOriginalNotice(task) {
  if (!task || task.status !== "mail_received") return "";
  if (task.original_error) return task.original_error;
  if (task.original_synced) return translate("邮件正文已自动同步");
  return translate("正在自动同步邮件正文");
}

export function mailOriginalTone(task) {
  if (!task || task.status !== "mail_received") return "idle";
  if (task.original_error) return "error";
  if (task.original_synced) return "received";
  return "pending";
}

export function mailRemainingLabel(task) {
  if (!task) return "";
  if (task.status === "mail_received" || task.status === "expired" || task.status === "sync_failed") return "";
  if (task.countdown_ended) return translate("倒计时结束");
  return formatRemaining(task.remaining_ms);
}

export function formatRemaining(ms) {
  const seconds = Math.max(0, Math.ceil((Number(ms) || 0) / 1000));
  if (seconds === 0) return translate("已超时");
  const minutes = Math.floor(seconds / 60);
  const rest = seconds % 60;
  return minutes > 0
    ? translate("剩余 {0} 分 {1} 秒", minutes, rest)
    : translate("剩余 {0} 秒", rest);
}

export function formatMailTime(milliseconds, language = "zh-CN") {
  const value = Number(milliseconds);
  if (!Number.isFinite(value) || value <= 0) return "";
  return new Intl.DateTimeFormat(language, {
    month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit",
  }).format(new Date(value));
}

export function mailAccountName(account) {
  const label = String(account?.label || "").trim();
  if (label) return label;
  if (account?.number) return translate("Claude 账号 {0}", account.number);
  return translate("Claude 账号");
}

export function mailAccountInitial(account) {
  const name = mailAccountName(account).trim();
  return Array.from(name)[0] || "C";
}

export function mailMessagePath(accountID, messageID) {
  return `/mail/accounts/${encodeURIComponent(String(accountID))}/messages/${encodeURIComponent(String(messageID))}`;
}

export function mailOpenLinkPath(accountID, messageID) {
  return `${mailMessagePath(accountID, messageID)}/open-link`;
}

export function mailTaskPath(accountID) {
  return `/mail/accounts/${encodeURIComponent(String(accountID))}/tasks`;
}

export function mailSyncPath(accountID) {
  return `/mail/accounts/${encodeURIComponent(String(accountID))}/sync`;
}

// The server is authoritative; this mirror keeps a malformed or active URI out
// of the click handler before a request is made.
export function isPlainWebLink(value) {
  const raw = String(value || "").trim();
  if (!raw || /\s/.test(raw)) return false;
  let parsed;
  try {
    parsed = new URL(raw);
  } catch {
    return false;
  }
  if (parsed.protocol !== "https:" && parsed.protocol !== "http:") return false;
  if (parsed.username || parsed.password) return false;
  return Boolean(parsed.hostname);
}

export function messageLinkTarget(event) {
  const anchor = event.target?.closest?.("a[data-mail-link]");
  if (!anchor) return "";
  return anchor.getAttribute("data-mail-url") || anchor.getAttribute("href") || "";
}

export function mailNeedsService(state) {
  return Boolean(state && !state.configured);
}

const CLAUDE_LOGIN_PATTERN = /(secure link|sign in|log in|login|magic[\s-]?link|verif|auth|登录|验证)/i;

// Identifies official Anthropic / Claude sign-in or verification emails so the
// split inbox can surface them with a badge and quick filter.
export function isClaudeLoginMessage(item) {
  if (!item || typeof item !== "object") return false;
  const fromAddr = String(item.from?.address || "").toLowerCase();
  const fromName = String(item.from?.name || "").toLowerCase();
  const subject = String(item.subject || "");
  const preview = String(item.preview || "");
  const combined = `${subject} ${preview}`;
  const fromAnthropic = /(^|[.@])(anthropic\.com|claude\.ai)$/i.test(fromAddr.split("@")[1] || "")
    || /\b(anthropic|claude)\b/i.test(fromName);
  if (fromAnthropic && CLAUDE_LOGIN_PATTERN.test(combined)) return true;
  if (/\bclaude\b/i.test(subject) && CLAUDE_LOGIN_PATTERN.test(subject)) return true;
  return false;
}

function decodeHtmlAttr(value) {
  return String(value || "")
    .replace(/&amp;/g, "&")
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">");
}

function isOfficialClaudeHost(hostname) {
  const host = String(hostname || "").toLowerCase();
  return host === "claude.ai" || host.endsWith(".claude.ai")
    || host === "anthropic.com" || host.endsWith(".anthropic.com");
}

// Extracts sanitized mail links from server-rendered body_html and ranks
// official Claude / Anthropic sign-in URLs first for the detail action bar.
export function extractMailPrimaryLoginLink(bodyHtml) {
  const html = String(bodyHtml || "");
  if (!html) return null;
  const anchorPattern = /<a\b([^>]*)>([\s\S]*?)<\/a>/gi;
  const seen = new Set();
  const candidates = [];
  let match;
  while ((match = anchorPattern.exec(html)) !== null) {
    const attrs = match[1] || "";
    if (!/\bdata-mail-link\b/i.test(attrs)) continue;
    const dataUrl = attrs.match(/\bdata-mail-url\s*=\s*(?:"([^"]*)"|'([^']*)')/i);
    const href = attrs.match(/\bhref\s*=\s*(?:"([^"]*)"|'([^']*)')/i);
    const rawUrl = decodeHtmlAttr((dataUrl && (dataUrl[1] || dataUrl[2])) || (href && (href[1] || href[2])) || "").trim();
    if (!isPlainWebLink(rawUrl) || seen.has(rawUrl)) continue;
    seen.add(rawUrl);
    let parsed;
    try {
      parsed = new URL(rawUrl);
    } catch {
      continue;
    }
    const label = String(match[2] || "").replace(/<[^>]+>/g, " ").replace(/\s+/g, " ").trim();
    const official = isOfficialClaudeHost(parsed.hostname);
    const isMagic = official && /(magic-link|login|auth|verify|oauth)/i.test(parsed.pathname);
    const isSignInLabel = /(sign in|log in|verify|登录|验证)/i.test(label);
    const score = (isMagic ? 100 : 0) + (official ? 40 : 0) + (isSignInLabel ? 20 : 0);
    candidates.push({
      url: rawUrl,
      label,
      host: parsed.hostname,
      official,
      score,
    });
  }
  if (!candidates.length) return null;
  candidates.sort((a, b) => b.score - a.score);
  return candidates[0].official || candidates[0].score >= 20 ? candidates[0] : null;
}
