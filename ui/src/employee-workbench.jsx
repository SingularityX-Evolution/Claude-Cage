import { AccountEnvironment } from "./account-environment.jsx";
import React, { useEffect, useState } from "react";
import { api } from "./api";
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
  useEffect(() => {
    const controller = new AbortController();
    api("/claude-accounts", undefined, "GET", {}, { signal: controller.signal })
      .then(panel => setAccounts(panel.accounts || []))
      .catch(e => { if (!controller.signal.aborted) setError(e.message); });
    return () => controller.abort();
  }, []);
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
      {accounts.map(account => <div key={account.id}>
        <span>{account.label || account.email || account.name}</span>{" "}
        <AccountEnvironment environment={account.environment} />{" "}
        <button disabled={opening} onClick={() => openBrowser(account.id)}>{tr("打开账号浏览器")}</button>
      </div>)}
      {error && <p role="alert">{error}</p>}
    </section>
    {desktop && <div className="sso-desktop"><DesktopPane account={desktop} visible focused
      onControl={ignoreControl} close={() => setDesktop(null)} /></div>}
    <MailPanel onOpenDesktop={id => setDesktop({ id })} />
  </main>;
}
