import { AccountEnvironment } from "./account-environment.jsx";
import React, { useEffect, useState } from "react";
import { api, writeClipboard } from "./api";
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
  const [opening, setOpening] = useState(false);
  const [copiedId, setCopiedId] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    api("/claude-accounts", undefined, "GET", {}, { signal: controller.signal })
      .then(panel => setAccounts(panel.accounts || []))
      .catch(e => { if (!controller.signal.aborted) setError(e.message); });
    return () => controller.abort();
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
    setOpening(true);
    setError("");
    try {
      const instance = await api("/claude-account-browsers", { account_id: id });
      await api("/desktop-instances/" + instance.id + "/browser", {});
      setDesktop(instance);
    } catch (e) {
      setError(e.message);
    } finally {
      setOpening(false);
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
      {error && <p role="alert">{error}</p>}
    </section>
    {desktop && <div className="sso-desktop"><DesktopPane account={desktop} visible focused
      onControl={ignoreControl} close={() => setDesktop(null)} /></div>}
    <MailPanel onOpenDesktop={id => setDesktop({ id })} />
  </main>;
}
