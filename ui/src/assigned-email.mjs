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
      return (await writeClipboardFn(value)) !== false;
    } catch {
      // Fall through to browser clipboard / execCommand fallback.
    }
  }
  if (nav?.clipboard && typeof nav.clipboard.writeText === "function") {
    try {
      return (await nav.clipboard.writeText(value)) !== false;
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
  if (!hostCopied) return { hostCopied, guestSynced: false };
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
      if (await syncHostClipboard() !== false) guestSynced = true;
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
  try {
    const copied = typeof writeHost === "function"
      ? (await writeHost(value)) !== false
      : await copyTextWithFallback(value);
    if (!copied || typeof pasteNative !== "function") return false;
    if (typeof syncHostClipboard === "function" && await syncHostClipboard() === false) return false;
    return Boolean(await pasteNative(value));
  } catch {
    return false;
  }
}
