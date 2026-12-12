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
