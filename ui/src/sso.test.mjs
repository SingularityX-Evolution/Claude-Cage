import test from "node:test";
import assert from "node:assert/strict";
import { employeeEmail, employeeName, loginPath, safeReturnPath, ssoErrorText } from "./sso.mjs";

test("safeReturnPath keeps same-origin paths and rejects every redirect escape", () => {
  assert.equal(safeReturnPath("/workspace"), "/workspace");
  assert.equal(safeReturnPath("/workspace?tab=mail#top"), "/workspace?tab=mail#top");
  assert.equal(safeReturnPath(""), "/");
  assert.equal(safeReturnPath("https://evil.example/"), "/");
  assert.equal(safeReturnPath("//evil.example/"), "/");
  assert.equal(safeReturnPath("/\\evil.example"), "/");
  assert.equal(safeReturnPath("javascript:alert(1)"), "/");
});

test("loginPath never places an external target in the return parameter", () => {
  assert.equal(loginPath("https://evil.example/"), "/api/sso/login?return=%2F");
  assert.equal(loginPath("/workspace"), "/api/sso/login?return=%2Fworkspace");
});

test("ssoErrorText covers every server error code with a translated source string", () => {
  for (const code of ["forbidden", "domain", "unassigned", "state", "session", "denied", "config", "provider", "unknown"]) {
    const text = ssoErrorText(code);
    assert.ok(text.trim().length > 0, code);
    assert.doesNotMatch(text, /^[a-z_]+$/, code);
  }
  assert.notEqual(ssoErrorText("state"), ssoErrorText("forbidden"));
});

test("employee display fallbacks prefer the human name then email", () => {
  assert.equal(employeeName({ display_name: "Alice", email: "a@example.com" }), "Alice");
  assert.equal(employeeName({ email: "a@example.com" }), "a@example.com");
  assert.equal(employeeEmail({ email: "a@example.com" }), "a@example.com");
});
