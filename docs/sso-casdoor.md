# Casdoor 飞书单点登录与服务端员工隔离

本文件记录 Claude Cage 接入 `sso.singularity-x.ai`（Casdoor + 飞书）OIDC 登录的设计、配置、
安全边界和验证结果。所有示例值均为伪造值；仓库中不包含真实 `client_id`、`client_secret`、
Token 或员工隐私数据。

## 架构

- **只由受信任的 workbench 服务端读取 SSO 配置**：`internal/workbench/sso_*.go` 从进程环境读取
  `CAGE_SSO_*`，不下发到 renderer，也不编译进桌面发行包。
- **标准 OIDC Authorization Code + PKCE（S256）**：
  `GET /api/sso/login` 生成一次性 `state`、`nonce` 和服务端 `code_verifier`，把
  `code_challenge` 交给 IdP；`GET /api/sso/callback` 校验 `state`（服务端一次性记录 +
  SameSite=Lax 绑定 Cookie）、`nonce`、ID Token 的 RS256 签名、`iss`、`aud`、`exp`、`iat`
  和 `nbf`，再调用 `userinfo` 取员工身份。
- **Discovery / JWKS 缓存与轮换**：discovery 缓存 1 小时，JWKS 缓存 15 分钟；遇到未知 `kid`
  会立即刷新一次 JWKS，支持 IdP 轮换签名密钥而无需重启。
- **服务端员工会话**：登录成功后签发随机 HttpOnly、SameSite=Lax 的会话 Cookie，服务端内存保存
  员工 `sub`、规范邮箱、显示名、`isForbidden` 判定和获授权账号/邮箱映射；默认 8 小时过期。
  登出删除服务端会话并清除Cookie。
- **服务端强制授权**：启用 SSO 后，邮件与 Claude 账号相关 API 全部经过员工会话校验：
  - 未登录访问受保护 API → `401`；
  - 跨员工访问他人账号 ID、任务、邮件原件、开链或同步 → `403`；
  - `GET /api/mail` 与 `GET /api/claude-accounts` 只返回本人获授权账号；
  - `isForbidden=true`、邮箱域不在允许列表、未映射员工、无分配账号 → 登录被拒绝。
- **开放重定向防护**：`return` 参数只接受同站绝对路径，服务端与前端各校验一次；
  `https://…`、`//…`、反斜杠和控制字符一律回退到 `/`。
- **测试入口收敛**：`CAGE_MAIL_TEST_ENTRY` 默认关闭。启用 SSO 时，隔离测试入口仍要求员工会话，
  且只能对服务端映射给自己的测试账号发起；收件人永远来自服务端映射，请求里的 `recipient`
  会被严格 JSON 校验拒绝。
- **向后兼容**：未启用 SSO 时 `ssoProtect` 直接放行，原有本地工作台、launch ticket、
  `/api/session` Cookie、`mail-identities.json` v1 和全部既有基线行为保持不变。

## 服务端配置

| 变量 | 必填 | 说明 |
| --- | --- | --- |
| `CAGE_SSO_ENABLED` | 是 | `1`/`true` 才启用；缺省关闭。 |
| `CAGE_SSO_ISSUER` | 否 | 默认 `https://sso.singularity-x.ai`；必须是 HTTPS（仅测试回环允许 HTTP）。 |
| `CAGE_SSO_CLIENT_ID` | 启用时是 | Casdoor application 的 client id。 |
| `CAGE_SSO_CLIENT_SECRET` | 否 | 仅 confidential client 需要；public client 走纯 PKCE。 |
| `CAGE_SSO_REDIRECT_URL` | 启用时是 | 必须是绝对回调地址，例如 `http://localhost:<port>/api/sso/callback`。 |
| `CAGE_SSO_ALLOWED_DOMAINS` | 否 | 逗号分隔的员工邮箱域，例如 `singularity-x.ai`；未配置时只依赖显式员工映射。 |
| `CAGE_SSO_SCOPES` | 否 | 默认 `openid profile email`，必须包含 `openid`。 |

Casdoor 侧需要（真实联调前由定海确认）：

1. `organization`、`application` 名称；
2. 该 application 的 `client_id`（以及是否有 `client_secret`）；
3. 把精确的 `CAGE_SSO_REDIRECT_URL` 注册为回调地址；
4. 员工邮箱字段约定（`email` / `preferred_username` / 其他）和 `isForbidden` 的返回位置；
5. 是否已开启 `openid`、`profile`、`email` scope。

## 员工身份映射（`mail-identities.json`）

版本 2 在既有 v1 的 `accounts` / `test_accounts` 基础上增加 `employees`，v1 文件仍可读取：

```json
{
  "version": 2,
  "accounts": {
    "0123456789abcdef01234567": "alice+claude@singularity-x.ai"
  },
  "test_accounts": ["0123456789abcdef01234567"],
  "employees": [
    {
      "subject": "casdoor-subject-alice",
      "email": "alice@singularity-x.ai",
      "display_name": "Alice Example",
      "accounts": [
        {
          "account_id": "0123456789abcdef01234567",
          "mailbox": "alice+claude@singularity-x.ai"
        }
      ]
    }
  ]
}
```

- `subject` 与 `email` 至少提供一个；两者都匹配时 `subject` 优先。
- 每个员工可映射一个或多个受管 Claude 账号，每个账号必须带服务端分配邮箱。
- 员工邮箱在所有员工之间唯一，分配邮箱在全局唯一；员工条目与旧 `accounts` 冲突时会拒绝加载。
- 该文件由管理员维护，没有任何 HTTP 路由可以写入。

## 验证结果

- `go test ./internal/workbench -run 'TestSSO' -count=1`：全部通过。覆盖正常登录/登出、
  员工账号与邮箱映射、401/403、`isForbidden`、未映射、错误 `state`/`nonce`/签名/过期
  token、开放重定向、JWKS 轮换、测试入口隔离与未启用 SSO 的向后兼容。
- `go vet ./internal/workbench`：通过。
- `ui: node --test src/*.test.mjs`：425 项通过（含 14 套 locale 键一致性）。
- `ui: npm run build`：通过，`Verified 36 frontend build resources`。
- 全量 `go test ./internal/workbench -count=1` 在 worker 沙盒中 1479 个用例通过、35 个失败；
  失败全部是 PTY/终端/进程类用例（`out of pty devices`、`无法创建终端连接`、`/dev/fd`
  受限等），没有 SSO / Auth / Mail / Workbench 用例失败。SSO 与邮件专项均通过。
- 浏览器验证：本地伪造 OIDC IdP（真实 RSA/JWKS、discovery、PKCE、state/nonce、userinfo、
  登出）+ `ego-browser`，不抢占主人屏幕。截图与步骤见 `docs/sso-e2e/README.md`。

## 真实联调前提

拿到定海确认的 Casdoor `organization` / `application` / `client_id` / `redirect_uri` /
员工邮箱字段后：

1. 在 Casdoor 注册回调地址并授予 `openid profile email`；
2. 在服务端配置表中填入真实值（不要提交到仓库）；
3. 用真实员工账号验证登录、拒绝非允许域、拒绝未映射员工和登出；
4. 确认 Casdoor 的 `isForbidden`、`displayName`、`tag`、`title` 字段实际返回位置；
5. 若使用 confidential client，再验证 `client_secret` 的 token 端点交换。

在上述真实配置到位前，PR #2 只用伪造 IdP 验证协议与授权边界，不宣称已完成真实飞书联调。
