import React, { useCallback, useEffect, useRef, useState } from "react";
import { Check, Copy, Inbox, RefreshCw, ShieldAlert } from "lucide-react";
import { api, writeClipboard } from "./api";
import { copyTextWithFallback } from "./assigned-email.mjs";
import { activeInterfaceLanguage, useTranslation } from "./interface-language.mjs";
import {
  MAIL_POLL_INTERVAL_MS,
  formatMailTime,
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

export function MailPanel({ visible = true, onStatus, onOpenTab, onOpenDesktop }) {
  const tr = useTranslation();
  const language = activeInterfaceLanguage();
  const { state, error, busy, load, openLink, syncNow } = useMail(visible);
  const [selected, setSelected] = useState("");
  const [selectedMessage, setSelectedMessage] = useState("");
  const [message, setMessage] = useState(null);
  const [messageError, setMessageError] = useState("");
  const [messageBusy, setMessageBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const [copiedMailbox, setCopiedMailbox] = useState("");
  const copyTimer = useRef();
  useEffect(() => () => clearTimeout(copyTimer.current), []);
  const accounts = state?.accounts || [];
  const account = accounts.find((item) => item.account_id === selected) || accounts[0];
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

  useEffect(() => {
    if (!account || !selectedMessage) {
      setMessage(null);
      setMessageError("");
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

  const followLink = async (event) => {
    const target = messageLinkTarget(event);
    if (!target) return;
    event.preventDefault();
    if (!account || !message) return;
    if (!isPlainWebLink(target)) {
      setNotice(tr("只能打开邮件中的普通网页链接"));
      return;
    }
    try {
      const result = await openLink(account.account_id, message.id, target);
      setNotice(tr("已在{0}的账号浏览器中打开链接。", mailAccountName(account)));
      onStatus?.(tr("已在账号浏览器中打开链接"));
      if (result?.tab?.id) onOpenTab?.(result.tab);
      else if (result?.desktop_instance_id) onOpenDesktop?.(result.desktop_instance_id);
    } catch (e) {
      setNotice(e.message);
    }
  };

  return (
    <div className="mail-panel">
      <div className="mail-toolbar">
        <div>
          <h2>{tr("用户消息")}</h2>
          <p>{tr("自动回填并实时同步已分配账号的受管邮件，在内置浏览器中打开官方链接。")}</p>
        </div>
        <button className="text-button" onClick={refreshInbox} disabled={busy !== ""}>
          <RefreshCw size={15} />{tr("检查新邮件")}
        </button>
      </div>

      {account?.mailbox && (
        <div className="mail-mailbox-pill" role="region" aria-label={tr("当前收信邮箱")}>
          <div className="mail-mailbox-pill-main">
            <span className="mail-mailbox-pill-label">{tr("当前收信邮箱")}：</span>
            <code className="mail-mailbox-pill-value" dir="ltr">{account.mailbox}</code>
            <span className="mail-mailbox-pill-hint">{tr("仅限使用此邮箱登录")}</span>
          </div>
          <button
            type="button"
            className={`mail-mailbox-copy${copiedMailbox === account.mailbox ? " is-copied" : ""}`}
            onClick={() => copyMailbox(account.mailbox)}
          >
            {copiedMailbox === account.mailbox ? <Check size={13} /> : <Copy size={13} />}
            <span>{copiedMailbox === account.mailbox ? tr("已复制") : tr("复制")}</span>
          </button>
        </div>
      )}

      {state && !state.configured && (
        <div className="mail-banner">
          <ShieldAlert size={16} />
          <span>{tr("此工作台尚未配置邮件服务，消息页只显示本机已授权的邮件副本。")}{state.config_error ? ` ${tr(state.config_error)}` : ""}</span>
        </div>
      )}
      {(error || state?.identity_error) && (
        <div className="mail-banner error" role="alert">{error || tr(state.identity_error)}</div>
      )}
      {state?.test_error && <div className="mail-banner error">{tr(state.test_error)}</div>}
      {notice && <div className="mail-banner" role="status">{notice}</div>}

      <div className="mail-layout">
        <nav className="mail-accounts" role="tablist" aria-label={tr("账号")}>
          {accounts.map((item) => (
            <button key={item.account_id} role="tab" aria-selected={account?.account_id === item.account_id}
              className={`mail-account ${account?.account_id === item.account_id ? "selected" : ""}`}
              onClick={() => { setSelected(item.account_id); setSelectedMessage(""); setMessage(null); setNotice(""); }}>
              <span className="mail-avatar" aria-hidden="true">{mailAccountInitial(item)}</span>
              <span className="mail-account-copy">
                <strong>{mailAccountName(item)}</strong>
                {item.test_account && <small><span className="mail-test-badge">{tr("测试账号")}</span></small>}
                <small>{item.mailbox || tr("未分配接收邮箱")}</small>
                <small className={`mail-status ${mailSyncStatusTone(item)}`}>{mailSyncStatusLabel(item)}</small>
              </span>
            </button>
          ))}
          {!accounts.length && <p className="mail-empty">{tr("尚未配置任何 Claude 账号。")}</p>}
        </nav>

        <section className="mail-main">
          {!account ? <p className="mail-empty">{tr("请选择一个账号。")}</p> : (
            <>
              <div className="mail-account-header">
                <div>
                  <h3>{mailAccountName(account)}</h3>
                  <p>{account.mailbox ? tr("已分配收件邮箱：{0}", account.mailbox) : tr("未分配接收邮箱，请联系管理员在服务端配置。")}</p>
                </div>
                <div className="mail-task-actions">
                  <span className={`mail-status ${mailSyncStatusTone(account)}`}>
                    {mailSyncStatusLabel(account)}
                  </span>
                </div>
              </div>

              {account.sync_error && (
                <div className="mail-banner error" role="status">{account.sync_error}</div>
              )}

              <div className="mail-messages">
                <h4>
                  {tr("邮件副本")}
                  <span>{account.messages?.length || 0}</span>
                  {account.last_sync_at > 0 && (
                    <small className="mail-task-meta"> · {tr("最近同步 {0}", formatMailTime(account.last_sync_at, language))}</small>
                  )}
                </h4>
                {!account.messages?.length ? (
                  <p className="mail-empty">{tr("暂无邮件副本。历史邮件与新到达的授权邮件会自动同步到此处。")}</p>
                ) : (
                  <ul>
                    {account.messages.map((item) => (
                      <li key={item.id}>
                        <button className={`mail-message-row ${selectedMessage === item.id ? "selected" : ""}`}
                          onClick={() => setSelectedMessage(item.id)}>
                          <span className="mail-message-subject">
                            {item.test && <span className="mail-test-badge">{tr("测试副本")}</span>}
                            {item.subject || tr("（无主题）")}
                          </span>
                          <span className="mail-message-meta">
                            {item.from?.name || item.from?.address || tr("未知发件人")} · {formatMailTime(item.date, language)}
                          </span>
                          {item.preview && <span className="mail-message-preview">{item.preview}</span>}
                        </button>
                      </li>
                    ))}
                  </ul>
                )}
              </div>

              {selectedMessage && (
                <article className="mail-detail">
                  {messageBusy && <p className="mail-empty">{tr("正在读取邮件副本…")}</p>}
                  {messageError && <p className="mail-banner error">{messageError}</p>}
                  {message && !messageBusy && (
                    <>
                      <header>
                        <h3>{message.subject || tr("（无主题）")}</h3>
                        {message.test && <span className="mail-test-badge">{tr("明确标注的测试副本")}</span>}
                        <dl>
                          <dt>{tr("发件人")}</dt><dd>{message.from?.name ? `${message.from.name} <${message.from.address}>` : message.from?.address}</dd>
                          <dt>{tr("收件人")}</dt><dd>{(message.to || []).map((address) => address.name ? `${address.name} <${address.address}>` : address.address).join("，")}</dd>
                          <dt>{tr("时间")}</dt><dd>{formatMailTime(message.date, language)}</dd>
                        </dl>
                      </header>
                      <div className="mail-body" onClick={followLink}
                        // The server sanitizes this copy and rewrites links for the account browser.
                        dangerouslySetInnerHTML={{ __html: message.body_html || "" }} />
                      <footer>
                        <Inbox size={14} />
                        {tr("邮件原件由受信邮件服务自动回填并实时同步；链接只会在该账号的 Cage 浏览器中打开。")}
                      </footer>
                    </>
                  )}
                </article>
              )}
            </>
          )}
        </section>
      </div>
    </div>
  );
}
