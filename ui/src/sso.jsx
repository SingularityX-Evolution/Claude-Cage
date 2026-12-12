import React, { Suspense, lazy, useCallback, useEffect, useLayoutEffect, useState } from "react";
import { LogIn, LogOut, LoaderCircle, ShieldCheck } from "lucide-react";
import { api } from "./api";
import { getClientContext, setClientContext } from "./client-context.mjs";
import { useTranslation } from "./interface-language.mjs";
import { employeeEmail, employeeName, loginPath, ssoErrorText } from "./sso.mjs";
import logo from "./logo.png";
import "./sso.css";

const EmployeeWorkbench = lazy(() => import("./employee-workbench.jsx"));

function LocalEmployeeWorkbench() {
  const [ready, setReady] = useState(false);
  useLayoutEffect(() => {
    const previous = getClientContext();
    setClientContext({ mode: "local", connection_id: "local" });
    setReady(true);
    return () => setClientContext(previous);
  }, []);
  // Mount children only once both HTTP and WebSocket calls target this workload.
  return <Suspense fallback={<SSOLoading />}>{ready && <EmployeeWorkbench />}</Suspense>;
}

function ssoReturnTarget() {
  return window.location.pathname + window.location.search;
}

function readErrorCode() {
  try {
    return new URLSearchParams(window.location.search).get("sso_error") || "";
  } catch {
    return "";
  }
}

function clearErrorParam() {
  try {
    const url = new URL(window.location.href);
    if (!url.searchParams.has("sso_error")) return;
    url.searchParams.delete("sso_error");
    window.history.replaceState(null, "", url.pathname + url.search + url.hash);
  } catch {
    /* Keep the current URL if the browser refuses history access. */
  }
}

function SSOLoading() {
  const tr = useTranslation();
  return (
    <main className="sso-gate sso-gate--loading" role="status">
      <LoaderCircle size={22} className="sso-spin" aria-hidden="true" />
      <span>{tr("正在读取登录状态…")}</span>
    </main>
  );
}

function SSOEntry({ error, busy, onLogin, onRetry, configError }) {
  const tr = useTranslation();
  return (
    <main className="sso-gate">
      <header className="sso-brand">
        <img src={logo} alt="" />
        <strong>Cage</strong>
        <span>{tr("员工登录")}</span>
      </header>
      <section className="sso-card" aria-labelledby="sso-title">
        <div className="sso-badge" aria-hidden="true">
          <ShieldCheck size={26} />
        </div>
        <h1 id="sso-title">{tr("员工登录")}</h1>
        <p className="sso-intro">{tr("请使用公司飞书账号登录 Cage 工作台。")}</p>
        {configError ? (
          <p className="sso-error" role="alert">{tr("单点登录尚未正确配置，请联系管理员。")}</p>
        ) : error ? (
          <p className="sso-error" role="alert">{error}</p>
        ) : null}
        <button type="button" className="sso-login" disabled={busy || configError} onClick={onLogin}>
          {busy ? <LoaderCircle size={18} className="sso-spin" /> : <LogIn size={18} />}
          {tr("使用飞书 / Casdoor 登录")}
        </button>
        {error && onRetry ? (
          <button type="button" className="sso-retry" onClick={onRetry}>{tr("重新读取登录状态")}</button>
        ) : null}
        <p className="sso-footnote">{tr("登录后只会显示分配给你的 Claude 账号与收件邮箱。")}</p>
      </section>
    </main>
  );
}

function SSOEmployeeBar({ employee, busy, onLogout }) {
  const tr = useTranslation();
  const name = employeeName(employee);
  const email = employeeEmail(employee);
  const initial = (name || email || "?").trim().slice(0, 1).toUpperCase();
  return (
    <div className="sso-employee" role="group" aria-label={`${tr("当前员工")}：${name}`}>
      <span className="sso-employee-avatar" aria-hidden="true">{initial}</span>
      <span className="sso-employee-text">
        <strong>{name}</strong>
        {email && email !== name ? <small>{email}</small> : null}
      </span>
      <span className="sso-employee-label">{tr("当前员工")}</span>
      <button type="button" className="sso-employee-logout" onClick={onLogout} disabled={busy}
        title={tr("退出登录")} aria-label={tr("退出登录")}>
        {busy ? <LoaderCircle size={15} className="sso-spin" /> : <LogOut size={15} />}
        {tr("退出登录")}
      </button>
    </div>
  );
}

// SSOGate renders the employee sign-in page when the trusted server has SSO
// enabled, and otherwise returns its children untouched so local workbenches
// stay backward compatible.
export function SSOGate({ children }) {
  const tr = useTranslation();
  const [status, setStatus] = useState(null);
  const [loadError, setLoadError] = useState(false);
  const [errorCode, setErrorCode] = useState(readErrorCode);
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const value = await api("/sso/status");
      if (typeof value?.enabled === "boolean") {
        setStatus(value);
        setLoadError(false);
      } else {
        setLoadError(true);
      }
    } catch {
      setLoadError(true);
    }
  }, []);

  useEffect(() => {
    if (errorCode) clearErrorParam();
    void load();
  }, [load]);

  useEffect(() => {
    if (!status?.authenticated) return;
    window.addEventListener("cage-sso-required", load);
    const timer = setTimeout(load, Math.max(0, (status.employee.expires_at + 1) * 1000 - Date.now()));
    return () => {
      clearTimeout(timer);
      window.removeEventListener("cage-sso-required", load);
    };
  }, [status, load]);

  const login = () => {
    setBusy(true);
    window.location.assign(loginPath(ssoReturnTarget()));
  };

  const logout = async () => {
    setBusy(true);
    try {
      await api("/sso/logout", {});
    } catch {
      /* Clear the local view even when the backend is already unreachable. */
    }
    window.location.assign("/");
  };

  if (!status && !loadError) return <SSOLoading />;
  if (!status) {
    return <main className="sso-gate"><section className="sso-card">
      <p className="sso-error" role="alert">{tr(ssoErrorText("provider"))}</p>
      <button type="button" className="sso-retry" onClick={() => { setLoadError(false); void load(); }}>
        {tr("重新读取登录状态")}
      </button>
    </section></main>;
  }
  if (!status.enabled) return children;
  if (status.config_error) return <SSOEntry configError busy={false} onLogin={() => {}} />;
  if (!status.authenticated) {
    return <SSOEntry error={errorCode ? tr(ssoErrorText(errorCode)) : loadError ? tr(ssoErrorText("provider")) : ""}
      busy={busy} onLogin={login} onRetry={() => { setErrorCode(""); setLoadError(false); void load(); }} configError={false} />;
  }
  if (status.employee.is_admin) return children;
  return (
    <div className="sso-shell">
      <SSOEmployeeBar employee={status.employee} busy={busy} onLogout={logout} />
      <LocalEmployeeWorkbench />
    </div>
  );
}
