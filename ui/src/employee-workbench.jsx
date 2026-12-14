import { AccountEnvironment } from "./account-environment.jsx";
import React, { useEffect, useRef, useState } from "react";
import { api, runDesktopJob, writeClipboard } from "./api";
import { copyTextWithFallback, resolveAccountAssignedEmail } from "./assigned-email.mjs";
import { MailPanel } from "./mail.jsx";
import { DesktopPane } from "./account-desktops.jsx";
import { useTranslation } from "./interface-language.mjs";

const ignoreControl = () => {};

export default function EmployeeWorkbench() {
  const tr = useTranslation();
  const [accounts, setAccounts] = useState([]);
  const [desktop, setDesktop] = useState(null);
  const [error, setError] = useState("");
  const launch = useRef(null);
  const [retryID, setRetryID] = useState("");
  const [opening, setOpening] = useState(false);
  const [copiedId, setCopiedId] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    api("/claude-accounts", undefined, "GET", {}, { signal: controller.signal })
      .then(panel => setAccounts(panel.accounts || []))
      .catch(e => { if (!controller.signal.aborted) setError(e.message); });
    return () => { controller.abort(); launch.current?.abort(); };
  }, []);
  const copyMailbox = async (id, email) => {
    setError("");
    setCopiedId("");
    const ok = await copyTextWithFallback(email, { writeClipboardFn: writeClipboard });
    if (!ok) {
      setError(tr("复制未完成，请重试"));
    } else {
      setCopiedId(id);
      setTimeout(() => setCopiedId((prev) => (prev === id ? "" : prev)), 2000);
    }
  };
  const openBrowser = async (id) => {
    launch.current?.abort();
    const controller = new AbortController();
    launch.current = controller;
    setDesktop(null);
    setRetryID("");
    setOpening(true);
    setError("");
    try {
      const instance = await api("/claude-account-browsers", { account_id: id }, "POST", {}, { signal: controller.signal });
      await runDesktopJob(instance.id, "browser", controller.signal);
      setDesktop(instance);
    } catch (e) {
      if (!controller.signal.aborted) {
        setDesktop(null);
        setRetryID(id);
        setError(e.message);
      }
    } finally {
      if (!controller.signal.aborted) setOpening(false);
    }
  };
  return <main className="sso-workbench">
    <section aria-label={tr("Claude 账号")}>
      <h1>{tr("Claude 账号")}</h1>
      {accounts.map(account => {
        const assignedEmail = resolveAccountAssignedEmail(account);
        return <div key={account.id}>
          <span>{account.label || account.email || account.name || assignedEmail}</span>{" "}
          {assignedEmail && <>
            <span className="sso-assigned-email">{tr("分配登录邮箱")}：<code dir="ltr">{assignedEmail}</code> ({tr("仅限使用此邮箱登录")})</span>{" "}
            <button type="button" onClick={() => copyMailbox(account.id, assignedEmail)}>
              {copiedId === account.id ? tr("已复制") : tr("复制")}
            </button>{" "}
          </>}
          <AccountEnvironment environment={account.environment} />{" "}
          <button disabled={opening} onClick={() => openBrowser(account.id)}>{tr("打开账号浏览器")}</button>
        </div>;
      })}
      {opening && <p role="status">{tr("正在启动服务…")}</p>}
      {error && <p role="alert">{error} {retryID && <button onClick={() => openBrowser(retryID)}>{tr("重试")}</button>}</p>}
    </section>
    {!opening && desktop && <div className="sso-desktop"><DesktopPane account={desktop} visible focused
      onControl={ignoreControl} close={() => setDesktop(null)} /></div>}
    <MailPanel onOpenDesktop={id => setDesktop({ id })} />
  </main>;
}
