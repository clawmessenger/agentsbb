# claw app session/init 契约冻结（rc-hub P1P2 · A1.2 / A1.3 / A1.4）

> 2026-12-22 · 研发工程师小英 → 架构师小爱 / 架构师小王 · 依据 `docs/engineering/2026-12-22-rc-hub-agentsbb-server-A1A4.md`（含 §4 小王裁决）。
> 代码基线：`feat/rc-hub-server-a1`（基于 `origin/main` `f18b06471`；`claw_app_access.go`、`claw_compat.go`）。
> 契约测试：`server/internal/handler/claw_app_access_test.go`（2026-12-22 扩展）。
> 本文描述**经 2026-12-22 裁决修订后的实现与冻结行为**；已裁决项与残余边界见 §9。

## 1. 范围与调用方

| 接口 | 调用方 | 说明 |
| --- | --- | --- |
| `POST /api/claw/app/session/init` | 璇玑 server | 按 `(app_id, externalUserId)` 幂等建/取虾说账号，返回 IM token |
| `POST /api/claw/app/web-login-ticket` | 璇玑 server（内嵌窗口） | 为已有账号签发 5 分钟一次性窗口登录票据；本文只列与 init 共用的鉴权/限流边界 |
| `POST /api/claw/app/session/rotate-token` | **仅设计，未实现** | 受控换 token（§5）；POC 证据前禁止上线 |

`unihub` 是璇玑使用的 `app_id`（`claw_app_clients.app_id='unihub'`）。璇玑自己的用户 ID（UniHub userId，UUID 字符串）直接作为 `externalUserId`。

## 2. 鉴权（应用级凭据）

请求头：

| Header | 要求 |
| --- | --- |
| `X-App-Id` | 必填；`^[a-z0-9][a-z0-9_-]{1,31}$`；首尾空白会被 trim |
| `X-App-Secret` | 必填；首尾空白会被 trim；库里只存 `sha256(secret)` 的 hex，常数时间比较 |

- 查库 `claw_app_clients WHERE app_id=$1`；**先判 `status` 是否等于 `active`，再校验 secret**。
- 失败响应：

| HTTP | `code` | `message` | 额外头 | 触发条件 |
| --- | --- | --- | --- | --- |
| 401 | 401 | `应用凭据无效` | `WWW-Authenticate: X-App-Id realm="agentsbb"` | 缺头、appId 格式非法、app 不存在、secret 不匹配 |
| 403 | 403 | `应用凭据已停用` | 无 | 行存在但 `status != 'active'`（含 secret 错误的情况，因为状态先判） |
| 500 | 500 | `校验应用凭据失败` | 无 | DB 查询错误 |
| 429 | 429 | `应用调用过于频繁，请稍后重试` | `Retry-After: 60` | 应用维度限流（§6） |

- 鉴权失败（401/403）不会写入任何账号/映射行。测试：`TestClawAppInitSessionAuthContract`。
- `status` 当前业务只使用 `active` / `disabled`（脚本只接受 `active` 行供应/轮换）。

## 3. `POST /api/claw/app/session/init`

### 3.1 请求体

`Content-Type: application/json`。字段（未知字段忽略；只解析第一个 JSON 值）：

| 字段 | 类型 | 必填 | 约束（按代码） | 说明 |
| --- | --- | --- | --- | --- |
| `externalUserId` | string | 是 | trim 后非空，UTF-8 **字节数 ≤ 200** | 璇玑传 UniHub userId（UUID） |
| `displayName` | string | 否 | trim 后 **rune 数 ≤ 64** | **璇玑不传**（§4.2）；传且与现值不同会更新昵称 |
| `avatarUrl` | string | 否 | trim 后 **字节数 ≤ 2048** | **璇玑不传**；传且与现值不同会更新头像 |

- 首次建号不传 `displayName` 时昵称兜底为 `犇马用户` + 派生 userId 末 4 位大写（确定性、可读）；不传 `avatarUrl` 用默认头像。
- 已存在账号时：空 `displayName`/空 `avatarUrl` **不会**抹掉已有昵称/头像；非空且不同才更新。
- 参数校验在鉴权与限流之后；校验失败不建号、不写映射。测试：`TestClawAppInitSessionValidationContract`。

### 3.2 成功响应

**所有 `session/init` 响应（成功与错误）均带 `Cache-Control: no-store`**，避免 token 被中间缓存/浏览器缓存。

HTTP 200，统一包络 `{code, message, data}`：

```json
{
  "code": 200,
  "message": "ok",
  "data": {
    "userId": "app_unihub_0123456789abcdef",
    "username": "app_unihub_0123456789abcdef",
    "nickname": "小英",
    "portraitUri": "https://example.test/a.png",
    "token": "rongcloud-user-token",
    "created": true
  }
}
```

| `data` 字段 | 语义 |
| --- | --- |
| `userId` | 确定性派生：`"app_" + appId + "_" + sha256(appId + "\0" + externalUserId)[:16]`，≤37 字符；同一 `(unihub, UniHub userId)` 永远相同 |
| `username` | 当前等于 `userId`（不可作为人类登录名） |
| `nickname` | 本次读到的昵称（传 `displayName` 时可能已更新） |
| `portraitUri` | 本次读到的头像 URL |
| `token` | 库内 `claw_im_users.rongcloud_token`；非空直接复用，仅缺失时 mint 并回写（§3.4） |
| `created` | 本次调用是否走新建路径；**不是唯一性判据**：并发首建可能双方都为 `true`（见 §3.5） |

### 3.3 错误响应

| HTTP | `code` | `message` | 触发条件 |
| --- | --- | --- | --- |
| 400 | 400 | `请求参数错误` | 空 body、非法 JSON、JSON 类型不匹配 |
| 400 | 400 | `externalUserId 不能为空且不超过 200 字符` | trim 后为空或字节数 > 200 |
| 400 | 400 | `displayName 不超过 64 字` | trim 后 rune 数 > 64 |
| 400 | 400 | `avatarUrl 不超过 2048 字符` | trim 后字节数 > 2048 |
| 401 | 401 | `应用凭据无效` | 见 §2 |
| 403 | 403 | `应用凭据已停用` | 见 §2 |
| 403 | 403 | `账号已被禁用` | `clawAppEnsureUser` 返回的账号 `status != 'active'`（在建号后、mint 前拦截；不会请求融云/写 token） |
| 429 | 429 | `应用调用过于频繁，请稍后重试` | 见 §6 |
| 500 | 500 | `初始化用户失败` | `clawAppEnsureUser` 出错（DB 等） |
| 500 | 500 | `获取IM Token失败` | 库内 token 为空且 mint 失败/融云未配置 |
| 500 | 500 | `校验应用凭据失败` | 鉴权阶段 DB 查询错误 |

> **包络（已裁决）**：维持 `clawEnvelope` 的 `data` `omitempty`，不改 `clawJSON`（全站影响大）。所有 nil data 的响应（包括全部错误）**省略 `data` 字段**，不是显式 `"data": null`；客户端必须把 `data` 当可选字段解析，不要假设错误时一定有 `data`。成功响应固定为 `{code:200, message:"ok", data:{...}}`。

### 3.4 token 语义：仅缺失才 mint

- 常规路径：非空 token 走快路径直接返回；空/纯空白 token 走事务级 PG advisory lock（key 按 userID 固定派生：`hashtextextended("claw_app_mint_token:"+userID, 0)`，锁随事务提交/回滚释放，跨副本生效），**锁内复查** `rongcloud_token`：已被其它请求回写则直接复用，仍为空才调用 `POST /user/getToken.json` 并在同一事务内 `UPDATE claw_im_users SET rongcloud_token=...` 后提交。
- 因而重复 init（包括璇玑 server 重试、多 daemon 重启后的重调）不会重签、不会顶掉其它在线端；并发首次 init 也只会 mint 一次，所有调用方得到同一 token，库值一致。mint 期间持有该用户的事务锁（同用户请求串行等待，其它用户互不影响）。
- 测试：`TestClawAppInitSessionReusesStoredTokenWithoutMint`（完全不配置融云也能 200 返回旧 token）、`TestClawAppInitSessionMintsOnlyWhenTokenMissing`（假融云：mint 恰好 1 次并回写，第二次不再调用）、`TestClawAppInitSessionConcurrentIdempotency`（假融云每次返回不同 token，6 并发全部 200、返回同一 token、融云调用恰好 1 次、库值一致）。

### 3.5 幂等、并发与 `created`

- 账号主键 `claw_im_users.user_id = clawAppUserID(appId, externalUserId)` 确定性；映射表 `claw_app_identities` 主键 `(app_id, external_user_id)`，写入用 `ON CONFLICT DO UPDATE`；建号用 `ON CONFLICT (user_id) DO NOTHING` 后读回 → 并发收敛到同一账号，只有 1 行映射、1 行用户。
- 并发首次建号时可能多个请求都走新建分支并返回 `created=true`；契约要求调用方以 `userId`/`token` 判断身份，**禁止用 `created` 做唯一性/去重控制**。
- 测试：`TestClawAppEnsureUserIsIdempotent`、`TestClawAppInitSessionConcurrentIdempotency`（6 并发：全部 200、同一 userId/token、融云 mint 恰好 1 次、DB 恰好 1 行映射 + 1 行用户）。

### 3.6 禁用账号与 `web-login-ticket` 共用边界

- 请求体：`externalUserId`（同 §3.1 约束）；无账号时先 `clawAppEnsureUser` 再签发 5 分钟一次性票据（存 `im_web_login_sessions`，只存 sha256）。
- 共用 §2 鉴权与 §6 应用限流（和 init 共用同一应用令牌桶）。
- 账号 `status != 'active'` 时：`web-login-ticket` 与 `session/init` **都**返回 HTTP 403 + `{code:403, message:"账号已被禁用"}`；`session/init` 在建号后、mint 前拦截，不调融云、不写 token。测试：`TestClawAppWebLoginTicketRejectsDisabledUser`、`TestClawAppInitSessionRejectsDisabledUserBeforeMint`。
- `web-login-ticket` 的所有响应（成功含票据 / 错误）同样带 `Cache-Control: no-store`（票据是敏感凭据）。测试：`TestClawAppWebLoginTicketSetsNoStoreOnSuccess`、`TestClawAppWebLoginTicketRejectsDisabledUser`。

## 4. 璇玑 server 接入要求（裁决 §4.2/§4.3）

1. 调用 `POST /api/claw/app/session/init`，Header `X-App-Id: unihub` + `X-App-Secret: <部署 secret>`；body 只传 `{"externalUserId": "<UniHub userId>"}`，**不传 `displayName`/`avatarUrl`**。
2. **必须缓存** init 结果：按 UniHub userId 做内存/Redis 短 TTL 缓存（建议先按 5 分钟起步，配置化）+ **single-flight**（同一 user 并发只打一次 init）；禁止每条消息、每次 daemon 启动、每次 token 校验都打 init。
3. 解析统一包络：先看 HTTP 状态与 `code`；业务成功 `code==200`；不把 `created` 当唯一性判断，缓存/身份以 `userId` 和 `token` 为准。
4. 错误处理：401/403 视为配置/权限错误，不重试并告警；429 读 `Retry-After`（当前固定 60s）退避 + 抖动，且同样遵守 single-flight；5xx 指数退避有限重试；不要把 `X-App-Secret` 或 `token` 写日志。
5. 对 `token` 变化保持最终一致：拿到同一 `token` 时 hub `updateToken` 应为同值幂等；只有新值才触发单连接重连（见 §5）。

## 5. A1.3 token 失效恢复策略（设计定稿，rotate 接口未实现）

### 5.1 红线

- 璇玑 server **不得**长期持有用户 token、不得以用户 token 作 Bearer 调用 `/api/im/refresh-token`。
- 任何端不得在网络抖动/超时/上游 5xx 等普通瞬时错误时自动重签 token。
- 重签会使其它在线端（web/sidecar/多设备）手里的旧 token 失效并被踢；这是最后手段，不是常规重试。

### 5.2 常规路径（不新增写接口）

触发信号：hub 报 `auth_failed` / token 无效（连接鉴权失败）。

1. daemon（或璇玑 server）重新调用 `/api/kf/im/token`（走璇玑侧既有代理）。
2. agentsbb `session/init` 命中库内非空 token → 幂等返回**现有 token**，不重签、不顶在线。
3. hub 调 `updateToken(newToken)`：
   - 与当前 token 相同 → 幂等无操作；
   - 不同 → 仅重连该用户对应单条连接。
4. 若重连后仍 `auth_failed` 且拿到的 token **未变化**：**停止循环重试**，标记该用户 IM 降级 → 走 12s 轮询兜底；记录脱敏日志/告警（appId、userId 掩码、错误码，不含 token/secret）。
5. 仅当运维/产品确认需要强制换 token 时进入受控轮换（§5.3），且需先有 POC 证据。

### 5.3 受控 `POST /api/claw/app/session/rotate-token`（只设计，POC 前不实现）

- 鉴权：与 init 相同的 `X-App-Id` / `X-App-Secret`（应用级凭据，不需要用户 token）；只对注册为允许轮换的应用开放（首期仅 `unihub`）。
- 请求：`{"externalUserId": "<UniHub userId>"}`；响应复用 `{code,message,data}` 包络，`data` 至少含 `{userId, token}`（可按需带 `rotatedAt`；不返回 secret）。
- 语义：查映射找到 `claw_im_users.user_id`，调用融云 `getUserToken` 获取新 token 并**覆盖库值**；旧 token 立即失效，其它在线端会被踢 → 必须在调用方与文档中明确为预期影响。
- 防滥用：按 `userId`（或 `appId+userId`）**单飞**（同用户并发只执行一次，其余等待/复用结果）；同一用户**冷却 ≥ 10 分钟**；**每日配额上限**（按用户与按 app 两档，具体数值待 POC 后定）；应用级限流复用 §6 令牌桶（或独立更小额度）。
- 调用条件（仅璇玑 server 可调）：daemon 上报 `auth_failed` **且**当前缓存/库内 token 与失败时使用的 token 相同（确实换过 token 就不再 rotate，回到 §5.2 重取）；每次触发写审计日志：时间、appId、userId（可掩码）、原因、结果码，**不含 token/secret**。
- 审计/告警：单用户冷却触发、日配额耗尽、rotate 次数异常升高都要告警。
- POC 前置验证（实施前必须完成）：
  1. 同一 userId 重复调融云 `getToken` 是否返回相同 token、是否踢掉在线连接；
  2. 同一 userId 重复 `session/init` 是否幂等、不踢在线；
  3. rotate 之后 agentsbb web/sidecar 现有恢复路径（`/api/im/refresh-token`）行为；
  4. 多副本下 cooldown/配额/单飞是否需要 Redis（跨实例）；若需跨实例一致，按 2–3d 额外任务评估。
- 当前代码**不存在**该路由；本文仅冻结设计，实施需架构师按 POC 结果批准。

## 6. 限流（应用维度）

- 实现：进程内令牌桶 `clawAppRateLimiter`，按 `app_id` 分桶；桶容量 = `claw_app_clients.rate_per_min`（初始满桶），按 `rate/60` 每秒补充；`rate_per_min <= 0` 视为该应用不限流（生产不建议）。
- 配置读取：每次请求鉴权时读库 `rate_per_min`；改 DB 即刻在下一次请求生效（bucket 内 `rate` 变化时上限裁剪，补充按新速率，无需发版）；但**已有桶不会立刻补满新额度**，需等自然补充。新桶初始满。
- 多副本：**每副本各自计数**，集群实际额度 ≈ `rate_per_min × 副本数`（取决于负载均衡），重启/发版清零；这是已知限制，按用户限流或分布式限流是另立的 2–3d 可选任务。
- 触发顺序：鉴权成功 → 限流（失败 body 也扣令牌）→ 解析/校验 body → 建号/mint。`session/init` 与 `web-login-ticket` 共用同一应用桶。
- 429 响应：`Retry-After: 60`（固定值，不随剩余令牌精确计算）；body `{code:429,message:"应用调用过于频繁，请稍后重试"}`。测试：`TestClawAppInitSessionRateLimitContract`。

## 7. 日志/可观测（现状）

- 失败仅 `slog.Error`/`slog.Warn` 记录 `appId`、`userId`、`error`；不含 `X-App-Secret`、token 原文。成功路径暂无调用量/失败率/限流计数指标（A4 另行补充结构化脱敏日志与计数）。

## 8. A1.4 配额评估与公式

设：

- `U`：峰值窗口内会触发 init 的 UniHub 用户数（冷启动/发版后同时重连的用户数）；
- `c`：单用户在该窗口（按分钟计）的 init 次数（正常 1；若 daemon 每次启动/每条消息都调，按实际值，先按 1 估）；
- `R`：安全余量，取 2–3（裁决口径）；
- `N`：agentsbb server 副本数。

公式：

```
峰值 init 请求/分钟 = U × c
配置 rate_per_min（按副本均摊下限） >= ceil(U × c × R / N)
保守配置（不依赖负载均衡均摊，单副本可扛峰值） = ceil(U × c × R)
峰值 QPS ≈ U × c / 60
```

示例（均按 `R=2`、`N=2`）：`U=10,000, c=1/min` → 峰值 10,000 次/分钟（≈167 QPS）→ 每副本建议 `rate_per_min ≥ 10,000`（保守单副本 20,000）。默认 `120` 只够约 60 用户/分钟（按 R=2），**大客户必须调高**。

- 配置 SQL（改库即生效，无需发版；已存在的桶不会瞬时回满，按新速率补充）：
  ```sql
  UPDATE claw_app_clients SET rate_per_min = 10000, updated_at = now() WHERE app_id = 'unihub';
  ```
- 数值到达前：先按「用户数 × 冷启动峰值/分钟 × 2–3 倍余量」估一个上限并留观测，POC/灰度后按 429 率与 P95 调整；不要设 `0`（等于关闭限流）。
- 若产品要求按外部用户限流、跨副本分布式限流：不属于本次，单独立项（2–3d）。

## 9. 已裁决记录与残余边界

### 9.1 已裁决（不再待定）

1. **错误响应 `data` 省略**：**已裁决：维持 `clawEnvelope` 的 `data` `omitempty`，不改 `clawJSON`**（全站影响大）。`data` 视为可选字段；成功响应始终带 `data`。
2. **并发首次 mint**：**已裁决并实现**：事务级 PG advisory lock（按 userID 固定 key）+ 锁内复查 + 缺失才 mint 回写（§3.4）；恒返回库内同一 token，测试覆盖假融云每次返回不同 token 的 6 并发。
3. **禁用用户 init**：**已裁决并实现**：`session/init` 在建号后、mint 前检查 `status != 'active'` → 403 `账号已被禁用`（与 `web-login-ticket` 对齐，§3.3/§3.6）。
4. **`avatarUrl` 长度**：**已裁决并实现**：trim 后字节数 > 2048 → 400 `avatarUrl 不超过 2048 字符`（§3.1/§3.3）。
5. **安全响应头**：**已实现**：`session/init` 所有响应加 `Cache-Control: no-store`（§3.2）。
6. **`created` 并发不唯一**：已认可语义，契约明确不作唯一性判据（§3.5）。
7. **限流单副本进程内**：已认可现状；多副本实际额度 = 配置 × 副本数，大客户按 §8 计算并留余量，必要时应另立分布式限流任务。

### 9.2 残余边界（冻结，不阻塞）

- `session/init` 在 mint 期间持有该 userID 的 DB 事务与 advisory lock（同用户请求串行等待，其它用户不受影响）；依赖目标 DB 可用。
- 未知 JSON 字段忽略；只解析第一个 JSON 值（不拒绝尾部额外内容）。
- `rotate-token` 仍为设计稿（§5），未实现、未注册路由；POC 实测融云重复 `getToken` 行为后再决定。
- 失败日志只记 `appId`/`userId`/`error`；尚无调用量/限流指标（A4 另行补充）。

## 10. 契约测试与运行命令

测试文件：`server/internal/handler/claw_app_access_test.go`（新增用例均以 `TestClawAppInitSession*` / `TestClawAppWebLoginTicket*` 命名，需本地 PostgreSQL 并先执行 `go run ./cmd/migrate up`，无 DB 时自动 skip）。

已覆盖：

- token 复用不重签 + 2048 字节 avatar 边界 + `Cache-Control: no-store`：`TestClawAppInitSessionReusesStoredTokenWithoutMint`
- 仅空 token 才 mint 并回写：`TestClawAppInitSessionMintsOnlyWhenTokenMissing`
- 参数校验/边界（含 malformed JSON、长度、avatarUrl）：`TestClawAppInitSessionValidationContract`
- 401/403 停用/未授权（含 no-store）：`TestClawAppInitSessionAuthContract`
- 429 + `Retry-After`（含 no-store）：`TestClawAppInitSessionRateLimitContract`
- 并发幂等 + 单次 mint（假融云每次不同 token，6 并发）：`TestClawAppInitSessionConcurrentIdempotency`
- 禁用用户 init 403 且不调融云：`TestClawAppInitSessionRejectsDisabledUserBeforeMint`
- 禁用账号窗口票据 403：`TestClawAppWebLoginTicketRejectsDisabledUser`
- 既有确定性派生/限流桶/ensure 幂等/未知应用用例保留。

运行（在 `server/` 下）：

```bash
go test ./internal/handler -run 'TestClawApp' -count=1 -v
```
