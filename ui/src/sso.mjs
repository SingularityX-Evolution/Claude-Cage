// Pure helpers for the employee SSO entry. Kept framework-free so the locale
// and redirect rules can be unit tested without a browser.

// safeReturnPath only allows same-origin absolute paths. The server enforces
// the same rule again; the frontend copy keeps a malformed value from ever
// being placed in the login URL.
export function safeReturnPath(raw) {
  const value = typeof raw === "string" ? raw.trim() : "";
  if (!value.startsWith("/") || value.startsWith("//") || /[\\\r\n\t]/.test(value)) return "/";
  try {
    const url = new URL(value, "http://cage.local");
    if (url.origin !== "http://cage.local" || url.pathname.startsWith("//")) return "/";
    return url.pathname + url.search + url.hash;
  } catch {
    return "/";
  }
}

export function loginPath(returnTo) {
  return "/api/sso/login?return=" + encodeURIComponent(safeReturnPath(returnTo));
}

// ssoErrorText returns a catalog source string for a server error code. The
// translation layer localizes it like every other UI message.
export function ssoErrorText(code) {
  switch (code) {
    case "forbidden":
      return "该员工账号已被禁用，无法登录。";
    case "domain":
      return "该邮箱域名不在允许范围内。";
    case "unassigned":
      return "该员工尚未分配 Claude 账号或收件邮箱，请联系管理员。";
    case "state":
    case "session":
      return "登录请求已失效，请重新登录。";
    case "denied":
      return "登录未获得授权。";
    case "config":
      return "单点登录尚未正确配置，请联系管理员。";
    case "provider":
    default:
      return "登录服务暂时不可用，请稍后重试。";
  }
}

export function employeeName(employee) {
  if (!employee) return "";
  return employee.display_name || employee.email || employee.subject || "";
}

export function employeeEmail(employee) {
  return employee?.email || "";
}
