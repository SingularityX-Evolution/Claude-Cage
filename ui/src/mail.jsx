import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Check, Copy, ExternalLink, Inbox, RefreshCw, ShieldAlert } from "lucide-react";
import { api, writeClipboard } from "./api";
import { copyTextWithFallback } from "./assigned-email.mjs";
import { activeInterfaceLanguage, useTranslation } from "./interface-language.mjs";
import {
  MAIL_POLL_INTERVAL_MS,
  extractMailPrimaryLoginLink,
  formatMailTime,
  isClaudeLoginMessage,
  isPlainWebLink,
  mailAccountInitial,
  mailAccountName,
  mailMessagePath,
  mailOpenLinkPath,
  mailSyncPath,
  mailSyncStatusLabel,
  mailSyncStatusTone,
  messageLinkTarget,
} from "./mail.mjs";
import "./mail.css";

export function useMail(visible) {
  const [state, setState] = useState(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState("");
  const generation = useRef(0);
  const load = useCallback(async () => {
    const request = ++generation.current;
    try {
      const value = await api("/mail");
      if (generation.current === request) {
        setState(value);
        setError("");
      }
      return value;
    } catch (e) {
      if (generation.current === request) setError(e.message);
      throw e;
    }
  }, []);
  useEffect(() => {
    if (!visible) return undefined;
    let live = true;
    let timer;
    const poll = async () => {
      try {
        await load();
      } catch {
        /* Keep the last synced state while the workbench reconnects. */
      }
      if (live) timer = setTimeout(poll, MAIL_POLL_INTERVAL_MS);
    };
    poll();
    return () => {
      live = false;
      clearTimeout(timer);
      generation.current++;
    };
  }, [visible, load]);
  const openLink = useCallback(async (accountID, messageID, url) => {
    if (!isPlainWebLink(url)) throw new Error("只能打开邮件中的普通网页链接");
    return api(mailOpenLinkPath(accountID, messageID), { url });
  }, []);
  const syncNow = useCallback(async (accountID) => {
    setBusy(accountID);
    try {
      await api(mailSyncPath(accountID), {});
      return await load();
    } finally {
      setBusy("");
    }
  }, [load]);
  return { state, error, busy, load, openLink, syncNow };
}

// Unmount the entire reader on explicit revocation. This drops the list,
// selection and HTML together and invalidates outstanding detail requests.
export function MailPanel(props) {
  const [revoked, setRevoked] = useState(false);
  useEffect(() => {
    const clear = () => setRevoked(true);
    window.addEventListener("cage-sso-inactive", clear);
    window.addEventListener("cage-sso-required", clear);
    return () => {
      window.removeEventListener("cage-sso-inactive", clear);
      window.removeEventListener("cage-sso-required", clear);
    };
  }, []);
  return revoked ? null : <MailReader {...props} />;
}

function MailReader({ visible = true, onStatus, onOpenTab, onOpenDesktop }) {
  const tr = useTranslation();
  const language = activeInterfaceLanguage();
  const { state, error, busy, load, openLink, syncNow } = useMail(visible);
  const [selected, setSelected] = useState("");
  const [selectedMessage, setSelectedMessage] = useState("");
  const [filterMode, setFilterMode] = useState("all");
  const [message, setMessage] = useState(null);
  const [messageError, setMessageError] = useState("");
  const [messageBusy, setMessageBusy] = useState(false);
  const [openingLink, setOpeningLink] = useState(false);
  const [notice, setNotice] = useState("");
  const [copiedMailbox, setCopiedMailbox] = useState("");
  const copyTimer = useRef();
  const detailPaneRef = useRef(null);
  useEffect(() => () => clearTimeout(copyTimer.current), []);

  const accounts = state?.accounts || [];
  const account = accounts.find((item) => item.account_id === selected) || accounts[0];
  const allMessages = account?.messages || [];
  const claudeLoginCount = useMemo(
    () => allMessages.reduce((count, item) => count + (isClaudeLoginMessage(item) ? 1 : 0), 0),
    [allMessages],
  );
  const visibleMessages = useMemo(
    () => (filterMode === "claude" ? allMessages.filter(isClaudeLoginMessage) : allMessages),
    [allMessages, filterMode],
  );
  const primaryLoginLink = useMemo(
    () => (message ? extractMailPrimaryLoginLink(message.body_html) : null),
    [message],
  );

  const copyMailbox = async (mailbox) => {
    const ok = await copyTextWithFallback(mailbox, { writeClipboardFn: writeClipboard });
    if (ok) {
      clearTimeout(copyTimer.current);
      setCopiedMailbox(mailbox);
      onStatus?.(tr("已复制"));
      copyTimer.current = setTimeout(() => setCopiedMailbox(""), 2000);
    }
  };

  useEffect(() => {
    if (!accounts.length) {
      setSelected("");
      return;
    }
    if (!accounts.some((item) => item.account_id === selected)) {
      setSelected(accounts[0].account_id);
      setSelectedMessage("");
    }
  }, [state, selected, accounts]);

  // Default to the newest visible message so the right-hand reader is always populated.
  useEffect(() => {
    if (!visibleMessages.length) {
      if (selectedMessage) setSelectedMessage("");
      return;
    }
    if (!visibleMessages.some((item) => item.id === selectedMessage)) {
      setSelectedMessage(visibleMessages[0].id);
    }
  }, [account?.account_id, visibleMessages, selectedMessage]);

  useEffect(() => {
    if (detailPaneRef.current) {
      detailPaneRef.current.scrollTop = 0;
    }
  }, [selectedMessage, account?.account_id]);

  useEffect(() => {
    if (!account || !selectedMessage) {
      setMessage(null);
      setMessageError("");
      setMessageBusy(false);
      return undefined;
    }
    let live = true;
    setMessageBusy(true);
    api(mailMessagePath(account.account_id, selectedMessage))
      .then((value) => { if (live) { setMessage(value); setMessageError(""); } })
      .catch((e) => { if (live) { setMessage(null); setMessageError(e.message); } })
      .finally(() => { if (live) setMessageBusy(false); });
    return () => { live = false; };
  }, [account?.account_id, selectedMessage]);

  const refreshInbox = async () => {
    setNotice("");
    try {
      if (state?.configured && account?.mailbox) {
        await syncNow(account.account_id);
      } else {
        await load();
      }
    } catch (e) {
      setNotice(e.message);
    }
  };

  const openMessageUrl = async (target) => {
    if (!account || !message || !target) return;
    if (!isPlainWebLink(target)) {
      setNotice(tr("只能打开邮件中的普通网页链接"));
      return;
    }
    setOpeningLink(true);
    try {
      const result = await openLink(account.account_id, message.id, target);
      setNotice(tr("已在{0}的账号浏览器中打开链接。", mailAccountName(account)));
      onStatus?.(tr("已在账号浏览器中打开链接"));
      if (result?.tab?.id) onOpenTab?.(result.tab);
      else if (result?.desktop_instance_id) onOpenDesktop?.(result.desktop_instance_id);
    } catch (e) {
      setNotice(e.message);
    } finally {
      setOpeningLink(false);
    }
  };

  const followLink = async (event) => {
    const target = messageLinkTarget(event);
    if (!target) return;
    event.preventDefault();
    await openMessageUrl(target);
  };

  const lastSyncLabel = account?.last_sync_at > 0
    ? tr("最近同步 {0}", formatMailTime(account.last_sync_at, language))
    : "";

  return (
    <div className="mail-panel">
      <div className="mail-topbar" role="region" aria-label={tr("当前收信邮箱")}>
        <div className="mail-topbar-left">
          {account?.mailbox ? (
            <>
              <span className="mail-mailbox-pill-label">{tr("当前收信邮箱")}：</span>
              <code className="mail-mailbox-pill-value" dir="ltr">{account.mailbox}</code>
              <span className="mail-mailbox-pill-hint">{tr("仅限使用此邮箱登录")}</span>
              <button
                type="button"
                className={`mail-mailbox-copy${copiedMailbox === account.mailbox ? " is-copied" : ""}`}
                onClick={() => copyMailbox(account.mailbox)}
              >
                {copiedMailbox === account.mailbox ? <Check size={13} /> : <Copy size={13} />}
                <span>{copiedMailbox === account.mailbox ? tr("已复制") : tr("复制")}</span>
              </button>
            </>
          ) : (
            <span className="mail-topbar-empty">
              {accounts.length ? tr("未分配接收邮箱，请联系管理员在服务端配置。") : tr("尚未配置任何 Claude 账号。")}
            </span>
          )}
        </div>
        <div className="mail-topbar-right">
          {account && (
            <span className={`mail-sync-indicator ${mailSyncStatusTone(account)}`}>
              <span className="mail-sync-dot" aria-hidden="true" />
              <span>{mailSyncStatusLabel(account)}</span>
              {lastSyncLabel && <span className="mail-sync-time"> · {lastSyncLabel}</span>}
            </span>
          )}
          <button type="button" className="mail-refresh-button" onClick={refreshInbox} disabled={busy !== ""}>
            <RefreshCw size={14} className={busy !== "" ? "is-spinning" : ""} />
            <span>{tr("检查新邮件")}</span>
          </button>
        </div>
      </div>

      {accounts.length > 1 && (
        <nav className="mail-account-switcher" role="tablist" aria-label={tr("账号")}>
          {accounts.map((item) => (
            <button
              key={item.account_id}
              type="button"
              role="tab"
              aria-selected={account?.account_id === item.account_id}
              className={`mail-account-chip ${account?.account_id === item.account_id ? "selected" : ""}`}
              onClick={() => { setSelected(item.account_id); setSelectedMessage(""); setMessage(null); setNotice(""); }}
            >
              <span className="mail-avatar" aria-hidden="true">{mailAccountInitial(item)}</span>
              <span className="mail-account-chip-name">{mailAccountName(item)}</span>
              {item.test_account && <span className="mail-test-badge">{tr("测试账号")}</span>}
              {item.mailbox && <span className="mail-account-chip-mailbox" dir="ltr">{item.mailbox}</span>}
            </button>
          ))}
        </nav>
      )}

      {(state && !state.configured) || error || state?.identity_error || state?.test_error || account?.sync_error || notice ? (
        <div className="mail-alerts">
          {state && !state.configured && (
            <div className="mail-banner">
              <ShieldAlert size={15} />
              <span>{tr("此工作台尚未配置邮件服务，消息页只显示本机已授权的邮件副本。")}{state.config_error ? ` ${tr(state.config_error)}` : ""}</span>
            </div>
          )}
          {(error || state?.identity_error) && (
            <div className="mail-banner error" role="alert">{error || tr(state.identity_error)}</div>
          )}
          {state?.test_error && <div className="mail-banner error">{tr(state.test_error)}</div>}
          {account?.sync_error && <div className="mail-banner error" role="status">{account.sync_error}</div>}
          {notice && <div className="mail-banner" role="status">{notice}</div>}
        </div>
      ) : null}

      {!account ? (
        <div className="mail-empty-stage">
          <Inbox size={26} />
          <p>{accounts.length ? tr("请选择一个账号。") : tr("尚未配置任何 Claude 账号。")}</p>
        </div>
      ) : (
        <div className="mail-split">
          <aside className="mail-list-pane" aria-label={tr("邮件副本")}>
            <div className="mail-list-header">
              <div className="mail-list-title">
                <span>{tr("邮件副本")}</span>
                <span className="mail-list-count">{visibleMessages.length}</span>
              </div>
              <div className="mail-filter-group" role="tablist" aria-label={tr("邮件副本")}>
                <button
                  type="button"
                  role="tab"
                  aria-selected={filterMode === "all"}
                  className={`mail-filter-tab ${filterMode === "all" ? "selected" : ""}`}
                  onClick={() => setFilterMode("all")}
                >
                  {tr("全部")}
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={filterMode === "claude"}
                  className={`mail-filter-tab ${filterMode === "claude" ? "selected" : ""}`}
                  onClick={() => setFilterMode("claude")}
                >
                  <span>{tr("Claude 登录信")}</span>
                  {claudeLoginCount > 0 && <span className="mail-filter-count">{claudeLoginCount}</span>}
                </button>
              </div>
            </div>

            <div className="mail-list-scroll">
              {!visibleMessages.length ? (
                <p className="mail-list-empty">
                  {filterMode === "claude" && allMessages.length > 0
                    ? tr("暂无 Claude 登录验证邮件。点击「全部」可查看所有已同步邮件。")
                    : tr("暂无邮件副本。历史邮件与新到达的授权邮件会自动同步到此处。")}
                </p>
              ) : (
                <ul className="mail-list">
                  {visibleMessages.map((item) => {
                    const isClaude = isClaudeLoginMessage(item);
                    const sender = item.from?.name || item.from?.address || tr("未知发件人");
                    const isSelected = selectedMessage === item.id;
                    return (
                      <li key={item.id}>
                        <button
                          type="button"
                          aria-pressed={isSelected}
                          className={`mail-message-row${isSelected ? " selected" : ""}${isClaude ? " is-claude" : ""}`}
                          onClick={() => setSelectedMessage(item.id)}
                        >
                          <span className="mail-row-top">
                            <span className="mail-row-sender-wrap">
                              <span className="mail-row-sender">{sender}</span>
                              {isClaude && <span className="mail-claude-badge">{tr("Claude 登录")}</span>}
                            </span>
                            <span className="mail-row-time">{formatMailTime(item.date, language)}</span>
                          </span>
                          <span className="mail-message-subject">
                            {item.test && <span className="mail-test-badge">{tr("测试副本")}</span>}
                            {item.subject || tr("（无主题）")}
                          </span>
                          {item.preview && <span className="mail-message-preview">{item.preview}</span>}
                        </button>
                      </li>
                    );
                  })}
                </ul>
              )}
            </div>
          </aside>

          <section className="mail-detail-pane" ref={detailPaneRef} aria-label={tr("用户消息")}>
            {!selectedMessage ? (
              <div className="mail-empty-stage">
                <Inbox size={26} />
                <p>{tr("请选择左侧的一封邮件查看正文与登录链接。")}</p>
              </div>
            ) : (
              <article className="mail-detail">
                {messageBusy && <p className="mail-empty">{tr("正在读取邮件副本…")}</p>}
                {messageError && <p className="mail-banner error">{messageError}</p>}
                {message && !messageBusy && (
                  <>
                    <header className="mail-detail-header">
                      <div className="mail-detail-title-row">
                        <h3>{message.subject || tr("（无主题）")}</h3>
                        {message.test && <span className="mail-test-badge">{tr("明确标注的测试副本")}</span>}
                      </div>
                      <dl className="mail-detail-meta">
                        <dt>{tr("发件人")}</dt>
                        <dd>{message.from?.name ? `${message.from.name} <${message.from.address}>` : (message.from?.address || tr("未知发件人"))}</dd>
                        <dt>{tr("收件人")}</dt>
                        <dd>{(message.to || []).map((address) => address.name ? `${address.name} <${address.address}>` : address.address).join("，")}</dd>
                        <dt>{tr("时间")}</dt>
                        <dd>{formatMailTime(message.date, language)}</dd>
                      </dl>
                    </header>

                    {primaryLoginLink && (
                      <div className="mail-primary-action">
                        <button
                          type="button"
                          className="primary mail-open-login-button"
                          disabled={openingLink}
                          onClick={() => openMessageUrl(primaryLoginLink.url)}
                        >
                          <ExternalLink size={15} />
                          <span>{tr("在内置浏览器打开登录链接")}</span>
                        </button>
                        <span className="mail-primary-action-hint">
                          {tr("将在该账号的内置安全浏览器中打开官方链接")} · <code dir="ltr">{primaryLoginLink.host}</code>
                        </span>
                      </div>
                    )}

                    <div
                      className="mail-body"
                      onClick={followLink}
                      // The server sanitizes this copy and rewrites links for the account browser.
                      dangerouslySetInnerHTML={{ __html: message.body_html || "" }}
                    />

                    <footer className="mail-detail-footer">
                      <Inbox size={14} />
                      <span>{tr("邮件原件由受信邮件服务自动回填并实时同步；链接只会在该账号的 Cage 浏览器中打开。")}</span>
                    </footer>
                  </>
                )}
              </article>
            )}
          </section>
        </div>
      )}
    </div>
  );
}
