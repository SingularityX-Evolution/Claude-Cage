import React, { Suspense, lazy, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { Check, Copy, LogIn, LogOut, LoaderCircle, RefreshCw, ShieldAlert, ShieldCheck, WifiOff } from "lucide-react";
import { api, writeClipboard } from "./api";
import { copyTextWithFallback } from "./assigned-email.mjs";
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

export function SSOUnactivatedScreen({ employee, activation, busy, refreshing, refreshError, onRefresh, onLogout, onCopyEmail }) {
  const tr = useTranslation();
  const [copied, setCopied] = useState(false);
  const timer = useRef();
  useEffect(() => () => clearTimeout(timer.current), []);
  const email = activation?.ssoEmail || employeeEmail(employee);
  const unreachable = activation?.status === "unreachable";
  const handleCopy = async () => {
    if (!email) return;
    const ok = onCopyEmail
      ? await onCopyEmail(email)
      : await copyTextWithFallback(email, { writeClipboardFn: writeClipboard });
    if (ok !== false) {
      clearTimeout(timer.current);
      setCopied(true);
      timer.current = setTimeout(() => setCopied(false), 2000);
    }
  };
  return (
    <div className="sso-shell">
      <main className="sso-gate">
        <header className="sso-brand">
          <img src={logo} alt="" />
          <strong>Cage</strong>
          <span>{tr("账号激活状态")}</span>
        </header>
        <section className="sso-card sso-unactivated-card" aria-labelledby="sso-unactivated-title">
          <div className={`sso-badge${unreachable ? " sso-badge--warn" : " sso-badge--alert"}`} aria-hidden="true">
            {unreachable ? <WifiOff size={26} /> : <ShieldAlert size={26} />}
          </div>
          <h1 id="sso-unactivated-title">
            {unreachable ? tr("暂时无法连接账号激活校验服务") : tr("Claude 账号暂未激活，请联系管理员")}
          </h1>
          <p className="sso-intro">
            {unreachable
              ? tr("暂时无法连接账号激活校验服务，请检查网络或稍后重试。")
              : tr("你的企业飞书账号已登录成功，但尚未配置可用的已激活 Claude 邮箱，请联系管理员在后台为你绑定后点击刷新即可使用。")}
          </p>
          {email && (
            <div className="sso-unactivated-email" role="group" aria-label={tr("当前飞书邮箱")}>
              <span className="sso-unactivated-email-label">{tr("当前飞书邮箱")}</span>
              <div className="sso-unactivated-email-row">
                <code dir="ltr">{email}</code>
                <button type="button" className={`sso-copy-email${copied ? " is-copied" : ""}`} onClick={handleCopy}>
                  {copied ? <Check size={14} /> : <Copy size={14} />}
                  <span>{copied ? tr("已复制") : tr("复制飞书邮箱")}</span>
                </button>
              </div>
            </div>
          )}
          {refreshError && <p className="sso-error" role="alert">{refreshError}</p>}
          <div className="sso-unactivated-actions">
            <button type="button" className="sso-login" disabled={busy || refreshing} onClick={onRefresh}>
              {refreshing ? <LoaderCircle size={17} className="sso-spin" /> : <RefreshCw size={17} />}
              <span>{tr("重新检查激活状态")}</span>
            </button>
            <button type="button" className="sso-secondary-btn" disabled={busy || refreshing} onClick={onLogout}>
              <LogOut size={16} />
              <span>{tr("退出登录")}</span>
            </button>
          </div>
        </section>
      </main>
      <SSOEmployeeBar employee={employee} busy={busy} onLogout={onLogout} />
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
  const [refreshing, setRefreshing] = useState(false);
  const [refreshError, setRefreshError] = useState("");

  const revision = useRef(0);
  const load = useCallback(async () => {
    const current = ++revision.current;
    try {
      const value = await api("/sso/status");
      if (current !== revision.current) return;
      if (typeof value?.enabled === "boolean") {
        setStatus(value);
        setLoadError(false);
        setRefreshError("");
      } else {
        setLoadError(true);
      }
    } catch {
      setLoadError(true);
    }
  }, []);

  const refreshBinding = useCallback(async () => {
    const current = ++revision.current;
    setRefreshing(true);
    setRefreshError("");
    try {
      const value = await api("/sso/refresh-binding", {});
      if (current !== revision.current) return;
      if (typeof value?.enabled === "boolean") {
        setStatus(value);
        setLoadError(false);
      }
    } catch (e) {
      setRefreshError(e?.message || tr("暂时无法连接账号激活校验服务，请检查网络或稍后重试。"));
    } finally {
      setRefreshing(false);
    }
  }, [tr]);

  useEffect(() => {
    if (errorCode) clearErrorParam();
    void load();
  }, [load]);

  useEffect(() => {
    if (!status?.authenticated) return;
    const inactive = () => {
      ++revision.current;
      setStatus(previous => ({ ...previous, employee: { ...previous.employee, accounts: [] },
        claudeActivation: { activated: false, status: "disabled" } }));
    };
    const signedOut = () => {
      setStatus({ enabled: true, authenticated: false });
      void load();
    };
    window.addEventListener("cage-sso-inactive", inactive);
    window.addEventListener("cage-sso-required", signedOut);
    const timer = setTimeout(load, Math.max(0, (status.employee.expires_at + 1) * 1000 - Date.now()));
    return () => {
      clearTimeout(timer);
      window.removeEventListener("cage-sso-required", signedOut);
      window.removeEventListener("cage-sso-inactive", inactive);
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
  if (status.claudeActivation && status.claudeActivation.activated !== true) {
    return (
      <SSOUnactivatedScreen
        employee={status.employee}
        activation={status.claudeActivation}
        busy={busy}
        refreshing={refreshing}
        refreshError={refreshError}
        onRefresh={refreshBinding}
        onLogout={logout}
      />
    );
  }
  if (status.employee.is_admin) return children;
  return (
    <div className="sso-shell">
      <SSOEmployeeBar employee={status.employee} busy={busy} onLogout={logout} />
      <LocalEmployeeWorkbench />
    </div>
  );
}
