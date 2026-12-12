# Casdoor 飞书单点登录与服务端员工隔离

本文件记录 Claude Cage 接入 `sso.singularity-x.ai`（Casdoor + 飞书）OIDC 登录的设计、配置、
安全边界和验证结果。试点记录包含公开的应用标识 `client_id`。员工映射示例使用虚构身份。客户端密钥、令牌和实际员工映射保存在服务端。

## 架构

启用 `CAGE_SSO_ENABLED=1` 后，员工须通过浏览器直接访问工作负载的独立监听地址。桌面网关代理、已配对手机和没有员工会话的宿主机 CLI 都无法代为访问。

SSO 模式会跳过后台的自动桌面状态同步（auto-reconcile）和更新后的自动重新绑定。这两项后台任务缺少员工身份，无法判断可操作哪些桌面。

- **只由受信任的 workbench 服务端读取 SSO 配置**：`internal/workbench/sso_*.go` 从进程环境读取
  `CAGE_SSO_*`，不下发到 renderer，也不编译进桌面发行包。
- **标准 OIDC Authorization Code + PKCE（S256）**：
  `GET /api/sso/login` 生成一次性 `state`、`nonce` 和服务端 `code_verifier`，把
  `code_challenge` 交给 IdP；`GET /api/sso/callback` 校验 `state`（服务端一次性记录 +
  SameSite=Lax 绑定 Cookie）、`nonce`、ID Token 的 RS256 签名、`iss`、`aud`、`exp`、`iat`
  和 `nbf`，再调用 `userinfo` 取员工身份。
- **Discovery / JWKS 缓存与轮换**：discovery 缓存 1 小时，JWKS 缓存 15 分钟；遇到未知 `kid`
  会合并并发刷新。未命中或刷新失败后等待 5 秒重试，网络故障时缓存公钥最多使用 1 小时。
- **服务端员工会话**：登录成功后签发随机 HttpOnly、SameSite=Lax 的会话 Cookie，服务端内存保存
  员工 `sub`、规范邮箱、显示名、`isForbidden` 判定和获授权账号/邮箱映射；默认 8 小时过期。
  登出或到期会终止该会话打开的连接。HTTPS 回调和 TLS 请求使用 Secure Cookie。
- **服务端强制授权**：启用 SSO 后，工作台先校验员工会话，再分派 HTTP 和 WebSocket 请求。公开入口仅包含登录页面、静态资源和四个 SSO 端点。
  - 未登录访问受保护 API → `401`；
  - 跨员工访问他人账号 ID、任务、邮件原件、开链或同步 → `403`；
  - `GET /api/mail` 与 `GET /api/claude-accounts` 只返回本人获授权账号；
  - `isForbidden=true`、邮箱域不在允许列表、未映射员工、无分配账号 → 登录被拒绝。
- **开放重定向防护**：`return` 参数只接受同站绝对路径，服务端与前端各校验一次；
  `https://…`、`//…`、反斜杠和控制字符一律回退到 `/`。
- **测试入口收敛**：`CAGE_MAIL_TEST_ENTRY` 默认关闭。启用 SSO 时，隔离测试入口仍要求员工会话，
  且只能对服务端映射给自己的测试账号发起；收件人永远来自服务端映射，请求里的 `recipient`
  会被严格 JSON 校验拒绝。
- **向后兼容**：未启用 SSO 时使用原有的本机会话验证流程，原有本地工作台、launch ticket、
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
4. 员工邮箱字段 `email` 和验证字段 `email_verified` 的位置，以及 `isForbidden` 的返回位置；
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

- `sub`（也支持旧字段 `subject`）按原字符串精确匹配。仅填写邮箱的条目要求 IdP 在同一份身份声明中提供经过验证的邮箱。启用域名限制时，所有员工均须提供经过验证的裸邮箱地址，允许列表中的域名精确匹配。
- 普通员工只能查看分配给自己的账号、邮件和独立桌面。机器桌面、通用终端、项目、全局设置和设备控制需要在本地员工条目中显式配置 `"role": "admin"`。Casdoor 管理员身份不会授予此权限。
- 具有交互式 VM shell 的 Claude 终端同样属于管理员。固定登录命令的 PTY 按托管账号授权。SSO 员工直接连接工作负载监听器，网关不会使用共享的远程凭据代理员工会话。
- 每个受管账号仅允许一个员工拥有。SSO 工作区在首次迁移后自动解锁。修改映射后重启工作台，邮件服务和 SSO 在同一份完整校验通过的映射上运行。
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

## 真实飞书 Casdoor 联调（2026-12-12）

在隔离试点 `~/.cage-mail-pilot`（`http://localhost:17779`）使用 Casdoor 试点应用
`admin/claude-cage-pilot`（员工组织 `singularity-x`，Provider `admin/feishu`，
RS256，JWT-Custom 含 `Email`、`EmailVerified`、`DisplayName`、`IsForbidden`）
完成真实登录：

- Discovery / JWKS：完整可读，JWKS 含 RSA `RS256` 公钥（`kid=cert-built-in`，
  `kty=RSA`，`use=sig`）。
- 授权请求：`client_id=6f8654d04b6900daa874`、`response_type=code`、
  `code_challenge_method=S256`、`redirect_uri=http://localhost:17779/api/sso/callback`、
  `scope=openid profile email`；纯 PKCE，不发送 `client_secret`。
- 浏览器经 `accounts.feishu.cn` 授权一次（无需扫码或密码），
  `/api/sso/callback` 换码成功、无 `sso_error`；服务端完成 RS256 验签与
  `iss`/`aud`/`exp`/`iat`/`nonce` 校验。
- 员工字段（脱敏）：`sub` 为 35 字符、前缀 `ou_f`、不含连字符；
  `email` 稳定为 `t***@singularity-x.ai`；`email_verified=true`；
  `displayName` 为真实姓名（`田**`）；`isForbidden` 未阻止登录（false/absent）。
- 授权隔离：`/api/mail` 只返回映射账号（`c1e6…4e30`）及其既有 4 封邮件；
  `/api/claude-accounts` 只返回 1 个账号；跨员工账号 ID 的任务/原件请求返回
  `403`；登出后 `authenticated=false`，`/api/mail` 与 `/api/claude-accounts`
  恢复 `401`；`CAGE_MAIL_TEST_ENTRY` 保持关闭。
- 兼容性修复：claim 查找同时支持 `email`/`Email`、`displayName`/`DisplayName`、
  `emailVerified`/`EmailVerified`、`isForbidden`/`IsForbidden`/`is_forbidden`
  （bool 或字符串），并在员工状态中增加 `email_verified`；已补单测。
- 证据：本地 `~/.cage-mail-pilot/evidence/2026-12-12-real-feishu-e2e.json`
  与 7 张 `ego-browser` 截图，未提交到 Git/PR。Cage 不保留原始 ID Token、
  access token 或 Cookie，证据中不含原始 JWT。

## 上线前仍需

1. 为正式 workbench 地址在 Casdoor 注册新的精确回调地址，并替换
   `CAGE_SSO_REDIRECT_URL`；
2. 按部署方式确认 `CAGE_SSO_CLIENT_ID` 与是否需要 `CAGE_SSO_CLIENT_SECRET`；
3. 用正式员工名单维护 `mail-identities.json` v2 的 `employees` 映射，
   不要把真实映射文件提交进仓库；
4. 若 IdP 侧调整 `JWT-Custom` 字段名，用 `TestSSOClaimNamesAcceptCasdoorPascalCase`
   同类的用例先覆盖再上线。

## SSO 工作区密钥

启用 SSO 后，飞书登录决定谁可以进入工作台，服务端使用配置目录内的
`sso-workspace.key` 解锁工作区。该文件保存 32 字节原始数据密钥，按私有文件创建
（Unix 权限为 `0600`）。请将它纳入受保护的工作区备份，限制能读取配置目录的系统用户。
员工通过「当前员工」栏退出个人会话，其他员工可以继续工作。

新工作区首次启动时生成密钥。已有 `account.json` 的工作区由具有 `admin` 角色的
SSO 操作员一次性输入原密码，或用恢复密钥重置密码。服务端保存原有的数据密钥，
因此 Debian Chromium 钥匙环和密码库仍能读取原数据。后续 SSO 启动直接使用同一
密钥。文件损坏或权限不安全时，须恢复受保护的备份。切换模式前，请一起备份本地账户记录和 SSO 密钥。已有本地密码的工作区关闭 SSO 后可继续用原密码登录。首次升级时，尚无密钥绑定记录的旧账户需要管理员用原密码或恢复密钥确认一次。重新启用 SSO 时，服务端校验密钥与密码加密记录的绑定。校验失败，请从同一次备份恢复。

仅使用过 SSO 的工作区没有本地密码。关闭 SSO 后，工作台会拒绝在原目录注册本地账号。请恢复 SSO 配置，或为独立模式选择新目录。
