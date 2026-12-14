export function rememberOpener(target, previous) {
  // Navigation can omit openerId. Keep its UI return target without restoring
  // page-to-page access or changing Chromium's cross-origin opener policy.
  if (target.openerId || !previous?.openerId || target.targetId !== previous.targetId ||
      target.browserContextId !== previous.browserContextId) return target;
  return { ...target, openerId: previous.openerId };
}

export function targetAfterClose(targets, closed) {
  const opener = targets.get(closed?.openerId);
  if (opener && opener.targetId !== closed.targetId &&
      opener.browserContextId === closed.browserContextId) return opener.targetId;
  return targets.keys().next().value || "";
}

// Chromium must observe a minimized window to throttle its hidden pages.
// Withdrawing an X window alone leaves document.visibilityState visible.
// Visible guest browser windows always stay fullscreen so Chromium's own
// tab strip and address bar never appear inside the workbench browser frame.
export class BrowserVisibility {
  constructor(cdp, targets, canHide = async () => true, activeTarget = () => "") {
    this.cdp = cdp;
    this.targets = targets;
    this.canHide = canHide;
    this.activeTarget = activeTarget;
    this.visible = true;
    this.queue = Promise.resolve();
  }

  set(visible) {
    if (typeof visible !== "boolean") throw new Error("Invalid browser visibility");
    this.visible = visible;
    return this.sync();
  }

  sync() {
    const result = this.queue.catch(() => {}).then(() => this.apply());
    this.queue = result;
    return result;
  }

  // Lightweight self-healing check while visible: makes zero window mutations
  // when every mapped window is already fullscreen, and pulls any drifted
  // (normal/maximized) window back to fullscreen with active-window focus.
  healFullscreen() {
    const result = this.queue.catch(() => {}).then(() => this.healVisible());
    this.queue = result;
    return result;
  }

  activate(targetId) {
    const result = this.queue.catch(() => {}).then(async () => {
      await this.cdp("Target.activateTarget", { targetId });
      if (this.visible || !await this.canHide()) {
        const { windowId, bounds } = await this.cdp("Browser.getWindowForTarget", { targetId });
        const changed = await this.ensureFullscreen(windowId, bounds, { targetId });
        if (changed) {
          await this.cdp("Target.activateTarget", { targetId }).catch(() => {});
          const rechecked = await this.cdp("Browser.getWindowForTarget", { targetId });
          await this.ensureFullscreen(rechecked.windowId, rechecked.bounds, { targetId });
        }
      } else {
        await this.apply();
      }
    });
    this.queue = result;
    return result;
  }

  async ensureFullscreen(windowId, bounds, { targetId = "" } = {}) {
    if (bounds.windowState === "fullscreen") return false;
    if (bounds.windowState === "minimized") {
      await this.setBounds(windowId, { windowState: "normal" }, { allowMaximized: true });
    }
    try {
      await this.setBounds(windowId, { windowState: "fullscreen" });
    } catch (error) {
      // Restoring a minimized window can leave it maximized, or Openbox can
      // ignore a fullscreen request on an unfocused/newly-unminimized window
      // while leaving it normal. Re-read current state and recover cleanly.
      const { bounds: current } = await this.cdp("Browser.getWindowBounds", { windowId });
      if (current.windowState === "fullscreen") return true;
      if (current.windowState === "maximized") {
        await this.setBounds(windowId, { windowState: "normal" });
        await this.setBounds(windowId, { windowState: "fullscreen" });
        return true;
      }
      if (current.windowState === "normal" || current.windowState === "minimized") {
        if (targetId) {
          await this.cdp("Target.activateTarget", { targetId }).catch(() => {});
        }
        if (current.windowState === "minimized") {
          await this.setBounds(windowId, { windowState: "normal" }, { allowMaximized: true });
        }
        await this.setBounds(windowId, { windowState: "fullscreen" });
        return true;
      }
      throw error;
    }
    return true;
  }

  async setBounds(windowId, bounds, { allowMaximized = false } = {}) {
    await this.cdp("Browser.setWindowBounds", { windowId, bounds });
    // The CDP reply can precede the window manager's state transition.
    // Fullscreen/minimized changes must observe the intermediate state, which
    // Openbox may report as maximized instead of normal.
    for (let attempt = 0; attempt < 80; attempt++) {
      const current = await this.cdp("Browser.getWindowBounds", { windowId });
      const state = current.bounds.windowState;
      if (state === bounds.windowState || (allowMaximized && state === "maximized")) return;
      await new Promise(resolve => setTimeout(resolve, 25));
    }
    throw new Error("Browser window did not change state");
  }

  async collectWindows() {
    const active = this.activeTarget();
    const windows = new Map();
    let firstError = null;
    for (const targetId of this.targets()) {
      try {
        const win = await this.cdp("Browser.getWindowForTarget", { targetId });
        const existing = windows.get(win.windowId);
        if (!existing || targetId === active) {
          windows.set(win.windowId, { bounds: win.bounds, targetId });
        }
      } catch (error) {
        if (!firstError && this.targets().includes(targetId)) firstError = error;
      }
    }
    return { windows, active, firstError };
  }

  async healVisible() {
    if (!this.visible && await this.canHide()) return false;
    const { windows, active } = await this.collectWindows();
    let drifted = false;
    for (const entry of windows.values()) {
      if (entry.bounds.windowState !== "fullscreen") {
        drifted = true;
        break;
      }
    }
    if (!drifted) return false;
    await this.applyWindows(windows, active, true);
    return true;
  }

  async applyWindows(windows, active, visible) {
    // Process non-active windows first when restoring/showing so the active
    // window transitions last and finishes on top in the window manager.
    const entries = [...windows.entries()];
    if (visible && active) {
      entries.sort(([, a], [, b]) => {
        const aActive = a.targetId === active ? 1 : 0;
        const bActive = b.targetId === active ? 1 : 0;
        return aActive - bActive;
      });
    }

    let unminimized = false;
    let changed = false;
    let activeError = null;
    let otherError = null;
    let activeWindowId = null;

    for (const [windowId, entry] of entries) {
      const isActive = Boolean(active) && entry.targetId === active;
      if (isActive) activeWindowId = windowId;
      try {
        if (visible) {
          if (entry.bounds.windowState === "minimized") unminimized = true;
          if (await this.ensureFullscreen(windowId, entry.bounds, { targetId: entry.targetId })) {
            changed = true;
          }
        } else if (entry.bounds.windowState !== "minimized") {
          if (entry.bounds.windowState !== "normal") {
            await this.setBounds(windowId, { windowState: "normal" }, { allowMaximized: true });
          }
          await this.setBounds(windowId, { windowState: "minimized" });
          changed = true;
        }
      } catch (error) {
        if (isActive) activeError = error;
        else if (!otherError) otherError = error;
      }
    }

    if (visible && active && this.targets().includes(active) &&
        (unminimized || changed || activeError || windows.size > 1)) {
      let activeNeedsReassert = unminimized || changed || Boolean(activeError);
      if (!activeNeedsReassert && activeWindowId !== null) {
        const current = windows.get(activeWindowId);
        activeNeedsReassert = Boolean(current && current.bounds.windowState !== "fullscreen");
      }
      if (activeNeedsReassert) {
        try {
          await this.cdp("Target.activateTarget", { targetId: active });
          const win = await this.cdp("Browser.getWindowForTarget", { targetId: active });
          await this.ensureFullscreen(win.windowId, win.bounds, { targetId: active });
          activeError = null;
        } catch (error) {
          if (!activeError) activeError = error;
        }
      }
    }

    if (activeError) throw activeError;
    if (otherError) throw otherError;
  }

  async apply() {
    const visible = this.visible || !await this.canHide();
    const { windows, active, firstError } = await this.collectWindows();
    let applyError = null;
    try {
      await this.applyWindows(windows, active, visible);
    } catch (error) {
      applyError = error;
    }
    if (applyError) throw applyError;
    if (firstError) throw firstError;
  }
}
