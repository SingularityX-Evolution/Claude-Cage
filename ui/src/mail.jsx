import React, { useCallback, useEffect, useRef, useState } from "react";
import { Inbox, Mail, RefreshCw, ShieldAlert } from "lucide-react";
import { api } from "./api";
import { activeInterfaceLanguage, useTranslation } from "./interface-language.mjs";
import {
  MAIL_POLL_INTERVAL_MS,
  formatMailTime,
  formatRemaining,
  isPlainWebLink,
  mailAccountInitial,
  mailAccountName,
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
        /* Keep the last task state while the workbench reconnects. */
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
  const createTask = useCallback(async (accountID) => {
    setBusy(accountID);
    try {
      const task = await api(mailTaskPath(accountID), {});
      await load();
      return task;
    } finally {
      setBusy("");
    }
  }, [load]);
  const createTestTask = useCallback(async (accountID) => {
    setBusy(accountID);
    try {
      const task = await api("/mail/test-tasks", { account_id: accountID });
      await load();
      return task;
    } finally {
      setBusy("");
    }
  }, [load]);
  const openLink = useCallback(async (accountID, messageID, url) => {
    if (!isPlainWebLink(url)) throw new Error("只能打开邮件中的普通网页链接");
    return api(mailOpenLinkPath(accountID, messageID), { url });
  }, []);
  const retrySync = useCallback(async (accountID) => {
    setBusy(accountID);
    try {
      const task = await api(mailSyncPath(accountID), {});
      await load();
      return task;
    } finally {
      setBusy("");
    }
  }, [load]);
  return { state, error, busy, load, createTask, createTestTask, openLink, retrySync };
}

export function MailPanel({ visible = true, onStatus, onOpenTab, onOpenDesktop }) {
  const tr = useTranslation();
  const language = activeInterfaceLanguage();
  const { state, error, busy, load, createTask, createTestTask, openLink, retrySync } = useMail(visible);
  const [selected, setSelected] = useState("");
  const [selectedMessage, setSelectedMessage] = useState("");
  const [message, setMessage] = useState(null);
  const [messageError, setMessageError] = useState("");
  const [messageBusy, setMessageBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const accounts = state?.accounts || [];
  const account = accounts.find((item) => item.account_id === selected) || accounts[0];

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

  const startTask = async () => {
    if (!account) return;
    setNotice("");
    try {
      await createTask(account.account_id);
      setNotice(tr("已开始轮询验证邮件任务。"));
    } catch (e) {
      setNotice(e.message);
    }
  };

  const startTestTask = async () => {
    if (!account) return;
    setNotice("");
    try {
      await createTestTask(account.account_id);
      setNotice(tr("已向 mini 发起隔离测试任务，正在自动轮询。"));
    } catch (e) {
      setNotice(e.message);
    }
  };

  const retryOriginal = async () => {
    if (!account) return;
    setNotice("");
    try {
      await retrySync(account.account_id);
      setNotice(tr("已重新请求同步邮件正文。"));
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
          <p>{tr("查看已授权邮件副本，并在对应账号的 Cage 浏览器中打开普通网页链接。")}</p>
        </div>
        <button className="text-button" onClick={() => load().catch(() => {})} disabled={busy !== ""}>
          <RefreshCw size={15} />{tr("检查新邮件")}
        </button>
      </div>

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
                <small className={`mail-status ${mailStatusTone(item.task)}`}>{mailStatusLabel(item.task)}</small>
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
                  {account.test_account ? (
                    state?.test_entry ? (
                      <button className="primary" disabled={busy !== "" || !state?.configured}
                        onClick={startTestTask}>
                        <Mail size={15} />{tr("开始隔离测试任务")}
                      </button>
                    ) : (
                      <small className="mail-task-note">{tr("测试入口未启用。")}</small>
                    )
                  ) : (
                    <button className="primary" disabled={busy !== "" || !state?.configured || !account.mailbox}
                      onClick={startTask}>
                      <Mail size={15} />{tr("等待验证邮件")}
                    </button>
                  )}
                </div>
              </div>

              {account.task ? (
                <article className={`mail-task ${mailStatusTone(account.task)}`}>
                  <div className="mail-task-line">
                    <span className={`mail-status ${mailStatusTone(account.task)}`}>{mailStatusLabel(account.task)}</span>
                    {account.task.test && <span className="mail-test-badge">{tr("隔离测试入口")}</span>}
                    <span>{mailRemainingLabel(account.task)}</span>
                  </div>
                  <p>{account.task.recipient}</p>
                  <p className="mail-task-meta">
                    {tr("任务编号 {0}", account.task.id)} · {formatMailTime(account.task.started, language)}
                    {account.task.expires ? ` → ${formatMailTime(account.task.expires, language)}` : ""}
                  </p>
                  {(!account.task.test && !account.task.folder) && (
                    <p className="mail-task-note">{tr("每 5 秒轮询同一个任务；断线恢复后仍保留该编号。")}</p>
                  )}
                  {account.task.test && (
                    <p className="mail-task-note">{tr("任务由 mini 测试接口创建，Cage 已取回 ID 并每 5 秒轮询。")}</p>
                  )}
                  {mailStatusNotice(account.task) && <p className="mail-task-notice">{mailStatusNotice(account.task)}</p>}
                  {account.task.status === "mail_received" && (
                    <div className={`mail-original-sync ${mailOriginalTone(account.task)}`}>
                      <span>{mailOriginalNotice(account.task)}</span>
                      {account.task.original_retryable && (
                        <button className="text-button" disabled={busy !== ""} onClick={retryOriginal}>
                          <RefreshCw size={14} />{tr("重新同步正文")}
                        </button>
                      )}
                    </div>
                  )}
                </article>
              ) : (
                <p className="mail-task-empty">{tr("尚未建立验证邮件任务。邮件到达仅表示收到验证邮件，登录结果以官方客户端为准。")}</p>
              )}

              <div className="mail-messages">
                <h4>{tr("邮件副本")}<span>{account.messages?.length || 0}</span></h4>
                {!account.messages?.length ? (
                  <p className="mail-empty">{tr("暂无本机可读的邮件副本。邮件到达后会自动同步正文。")}</p>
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
                        {tr("正文由受信邮件服务在到件后自动同步到本机；链接只会在该账号的 Cage 浏览器中打开。")}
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
