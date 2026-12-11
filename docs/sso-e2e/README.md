# SSO UI 浏览器验证证据

验证日期：2026-12-11（本地伪造 OIDC IdP + `ego-browser`，不抢占主人屏幕）。

## 方法

`internal/workbench/sso_preview_test.go` 是一个默认跳过的预览 harness（`CAGE_SSO_PREVIEW=1`）。
它启动真实 SSO 后端（真实 RSA/JWKS、discovery、PKCE S256、state/nonce、token、userinfo、logout）
和一个只提供界面渲染所需最小 API 的本地 HTTP 服务，前端使用 `ui/` 构建产物
（`internal/workbench/web`）。伪造员工为 `Preview Employee <alice@singularity-x.ai>`，
不含任何真实员工数据。

运行方式：

```sh
CAGE_SSO_PREVIEW=1 go test ./internal/workbench -run TestSSOPreviewHarness -v -timeout 30m
# 终端输出的 URL 交给 ego-browser 打开
```

## 步骤与结果

1. 打开 `/`：显示「员工登录」入口、飞书 / Casdoor 登录按钮和说明文字。
   截图：`01-login-page.png`。
2. 点击登录：浏览器经伪造 IdP 授权码 + PKCE 回调，服务端建立员工会话。
   页面显示员工姓名、邮箱、「当前员工」标识和「退出登录」按钮；员工 API 状态为
   `authenticated:true`。截图：`02-employee-signed-in.png`。
3. 点击「退出登录」：服务端删除会话并清除 Cookie，页面回到登录入口；
   `GET /api/sso/status` 返回 `{enabled:true, authenticated:false}`。
   截图：`03-after-logout.png`。
4. 打开 `/?sso_error=unassigned`：展示未分配账号/邮箱的错误态。
   截图：`04-unassigned-error.png`。

浏览器 DOM 断言同时确认：登录按钮存在、员工栏文本为
`Preview Employee alice@singularity-x.ai 当前员工 退出登录`、登出后员工栏消失且登录按钮重新出现、
错误态文案为「该员工尚未分配 Claude 账号或收件邮箱，请联系管理员。」。

截图不含 Token、`client_secret`、服务端配置或真实员工信息。
