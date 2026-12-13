import test from "node:test";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { parseHTML } from "linkedom";
import React, { act } from "react";
import { createRoot } from "react-dom/client";
import { createServer } from "vite";

test("SSOGate blocks unactivated users, copies Feishu email, and unlocks immediately after refresh-binding", async (t) => {
  const { window } = parseHTML("<html><body><div id='root'></div></body></html>");
  const copied = [];
  Object.assign(globalThis, {
    window,
    Event: window.Event,
    document: window.document,
    HTMLElement: window.HTMLElement,
    MutationObserver: window.MutationObserver || class { observe() {} disconnect() {} },
    location: new URL("http://localhost:17779/"),
    IS_REACT_ACT_ENVIRONMENT: true,
  });
  window.location = globalThis.location;
  Object.defineProperty(globalThis, "navigator", {
    configurable: true,
    value: { clipboard: { writeText: async (text) => { copied.push(text); } } },
  });

  const vite = await createServer({
    root: fileURLToPath(new URL("../", import.meta.url)), configFile: false, appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
  });
  t.after(() => vite.close());
  const { SSOGate, SSOUnactivatedScreen } = await vite.ssrLoadModule("/src/sso.jsx");
  const { setClientContext } = await vite.ssrLoadModule("/src/client-context.mjs");
  setClientContext({ mode: "local", connection_id: "local" });

  let activated = false;
  let refreshCalls = 0;
  t.mock.method(globalThis, "fetch", async (path, options) => {
    if (path === "/api/sso/status") {
      return Response.json({
        enabled: true,
        authenticated: true,
        employee: {
          email: "newemp@singularity-x.ai",
          display_name: "New Employee",
          is_admin: true,
          email_verified: true,
          accounts: [],
          expires_at: Math.floor(Date.now() / 1000) + 3600,
        },
        claudeActivation: {
          status: activated ? "active" : "unactivated",
          activated,
          ssoEmail: "newemp@singularity-x.ai",
          claudeEmail: activated ? "newemp.claude@nadiguamusang.com" : "",
          checkedAt: "2026-12-13T05:00:00Z",
        },
      });
    }
    if (path === "/api/sso/refresh-binding") {
      assert.equal(options?.method, "POST");
      refreshCalls++;
      activated = true;
      return Response.json({
        enabled: true,
        authenticated: true,
        employee: {
          email: "newemp@singularity-x.ai",
          display_name: "New Employee",
          is_admin: true,
          email_verified: true,
          accounts: [{ account_id: "aaaaaaaaaaaaaaaaaaaaaaaa", mailbox: "newemp.claude@nadiguamusang.com" }],
          expires_at: Math.floor(Date.now() / 1000) + 3600,
        },
        claudeActivation: {
          status: "active",
          activated: true,
          ssoEmail: "newemp@singularity-x.ai",
          claudeEmail: "newemp.claude@nadiguamusang.com",
          checkedAt: "2026-12-13T05:00:05Z",
        },
      });
    }
    throw new Error("unexpected fetch: " + path);
  });

  const element = document.querySelector("#root");
  const root = createRoot(element);
  t.after(() => act(() => root.unmount()));

  await act(() => root.render(
    React.createElement(SSOGate, null, React.createElement("div", { id: "workbench-unlocked" }, "WORKBENCH_OK")),
  ));

  // Blocked while unactivated: workbench children MUST NOT render.
  assert.equal(element.querySelector("#workbench-unlocked"), null);
  assert.match(element.textContent, /Claude 账号暂未激活，请联系管理员/);
  assert.match(element.textContent, /newemp@singularity-x\.ai/);
  assert.ok(element.querySelector(".sso-employee"), "bottom-left Feishu employee bar must stay visible");

  // Copy Feishu email button copies and displays 已复制.
  const copyBtn = element.querySelector(".sso-copy-email");
  assert.ok(copyBtn);
  await act(async () => { copyBtn.click(); });
  assert.deepEqual(copied, ["newemp@singularity-x.ai"]);
  assert.match(copyBtn.textContent, /已复制/);

  // Clicking 重新检查激活状态 calls POST /api/sso/refresh-binding and unlocks workbench immediately.
  const refreshBtn = element.querySelector(".sso-login");
  assert.ok(refreshBtn);
  await act(async () => { refreshBtn.click(); });
  assert.equal(refreshCalls, 1);
  assert.ok(element.querySelector("#workbench-unlocked"), "workbench must unlock immediately after activation");
  assert.match(element.textContent, /WORKBENCH_OK/);

  // Unreachable state renders dedicated warning copy and still blocks workbench.
  await act(() => root.render(React.createElement(SSOUnactivatedScreen, {
    employee: { email: "newemp@singularity-x.ai", display_name: "New Employee" },
    activation: { status: "unreachable", activated: false, ssoEmail: "newemp@singularity-x.ai" },
    busy: false,
    refreshing: false,
    refreshError: "",
    onRefresh: () => {},
    onLogout: () => {},
  })));
  assert.match(element.textContent, /暂时无法连接账号激活校验服务/);
  assert.equal(element.textContent.includes("WORKBENCH_OK"), false);
});
