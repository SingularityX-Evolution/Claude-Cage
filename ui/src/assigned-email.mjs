// Pure helpers for RBAC-scoped assigned Claude login email display,
// dual host+guest clipboard copy, and native X11/VNC paste actions.

export function resolveAccountAssignedEmail(account) {
  const raw = account?.assignedEmail || account?.assigned_email || "";
  return typeof raw === "string" ? raw.trim() : "";
}

export function resolveBrowserAssignedEmail(tab, accounts = []) {
  const direct = resolveAccountAssignedEmail(tab);
  if (direct) return direct;
  const list = Array.isArray(accounts) ? accounts : [];
  const accountId = tab?.accountId || tab?.account_id || "";
  if (accountId) {
    const matched = list.find((item) => item?.id === accountId);
    const email = resolveAccountAssignedEmail(matched);
    if (email) return email;
  }
  if (tab?.login) {
    const candidates = [...new Set(list.map(resolveAccountAssignedEmail).filter(Boolean))];
    if (candidates.length === 1) return candidates[0];
  }
  return "";
}

export async function copyTextWithFallback(
  text,
  { writeClipboardFn, nav = globalThis.navigator, doc = globalThis.document } = {},
) {
  const value = String(text ?? "");
  if (!value) return false;
  if (typeof writeClipboardFn === "function") {
    try {
      await writeClipboardFn(value);
      return true;
    } catch {
      // Fall through to browser clipboard / execCommand fallback.
    }
  }
  if (nav?.clipboard && typeof nav.clipboard.writeText === "function") {
    try {
      await nav.clipboard.writeText(value);
      return true;
    } catch {
      // Fall through to execCommand fallback.
    }
  }
  if (doc?.createElement && doc.body?.appendChild && typeof doc.execCommand === "function") {
    const area = doc.createElement("textarea");
    area.value = value;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.left = "-9999px";
    area.style.top = "0";
    area.style.opacity = "0";
    doc.body.appendChild(area);
    try {
      area.focus();
      area.select();
      if (doc.execCommand("copy")) return true;
    } finally {
      area.remove();
    }
  }
  return false;
}

export async function copyAssignedEmail({
  email,
  writeHost,
  syncHostClipboard,
  syncGuestClipboard,
  focusRemote,
}) {
  const value = String(email || "").trim();
  if (!value) return { hostCopied: false, guestSynced: false };
  const hostCopied = await copyTextWithFallback(value, { writeClipboardFn: writeHost });
  let guestSynced = false;
  if (typeof syncGuestClipboard === "function") {
    try {
      guestSynced = Boolean(await syncGuestClipboard(value));
    } catch {
      guestSynced = false;
    }
  }
  if (typeof syncHostClipboard === "function") {
    try {
      await syncHostClipboard();
      guestSynced = true;
    } catch {
      // Shared clipboard WebSocket may be disconnected; noVNC clipboardPasteFrom already ran.
    }
  }
  if (typeof focusRemote === "function") {
    try { focusRemote(); } catch {}
  }
  return { hostCopied, guestSynced };
}

export async function pasteAssignedEmail({
  email,
  writeHost,
  syncHostClipboard,
  pasteNative,
}) {
  const value = String(email || "").trim();
  if (!value) return false;
  // Best-effort host clipboard sync so subsequent Cmd+V also has the email.
  try {
    await copyTextWithFallback(value, { writeClipboardFn: writeHost });
  } catch {}
  if (typeof syncHostClipboard === "function") {
    try { await syncHostClipboard(); } catch {}
  }
  if (typeof pasteNative !== "function") return false;
  return Boolean(await pasteNative(value));
}
