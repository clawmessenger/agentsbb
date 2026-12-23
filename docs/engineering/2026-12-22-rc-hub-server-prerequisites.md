# rc-hub server 侧一页前置清单（转用户/运维 · A3）

> 2026-12-22 · 研发工程师小英 → 架构师小爱/小王 转用户、运维、融云对接人。
> 目的：一次性收集/确认阻塞 P1P2 联调与上线的外部事项；**凭据走 secret 通道，不落仓库、不进聊天/工单截图**。

## A. 融云控制台/商务（负责人：运维 + 用户；对接融云）

| # | 事项 | 需要确认/动作 | 交付/验收 |
| --- | --- | --- | --- |
| A1 | 控制台权限 | 提供可查看/修改应用的融云控制台账号权限（或由运维代操作）；提供**测试 App/测试账号**用于 POC | 权限到位；测试 AppKey/AppSecret 经 secret 通道交付 |
| A2 | 多设备与槽位 | 确认「同账号跨机多设备同时在线」槽位与**多设备消息同步**开关当前状态；同平台多设备是否需提商务工单、周期/费用 | 书面开关状态与工单编号/预计完成时间 |
| A3 | 离线消息 | 确认离线消息 TTL（默认 7 天，可调 1–7 天）与单用户离线条数上限；按大客户诉求给出目标值及是否需工单 | 当前值 + 目标值 + 工单/变更记录 |
| A4 | 限频/配额 | 确认融云侧单应用/单用户 QPS、连接数、群/聊天室配额是否满足大客户；是否需提额 | 当前配额表/提额结论 |
| A5 | Webhook 回调 | 核对 agentsbb 现有 `/api/webhooks/rongcloud` 是否已在融云后台配置；明确回调地址、多回调/转发能力；确认与璇玑是否需要并存/转发（避免互相覆盖或重复消费） | 现有配置截图/说明 + 目标回调方案（含璇玑侧） |
| A6 | 区域/数据中心 | 确认应用所在数据中心区域与 agentsbb 使用的 `https://api.rong-api.com` 一致；跨区/海外是否有额外域名或延迟要求 | 确认区域 + 域名/证书结论 |
| A7 | 推送证书（如启用） | 确认 POC/首期是否需要离线推送（APNs/FCM/厂商通道）；需要则提供证书/配置要求 | 需要/不需要书面结论；需要时证书经 secret 通道 |

## B. 凭据与账号（负责人：用户/运维/璇玑侧；禁止明文落仓/进聊天）

| # | 事项 | 需要确认/动作 | 交付/验收 |
| --- | --- | --- | --- |
| B1 | 融云 AppKey/AppSecret（给璇玑 server） | 与 agentsbb 同 App 的 AppKey/AppSecret 交璇玑 server，仅用于 REST publish/群管理等签名；**不用于 getToken、不下发 CLI** | 经 secret manager/受控通道交付；确认未写进仓库/聊天 |
| B2 | `claw_app_clients` `unihub` secret | 生成本次 `X-App-Secret`（32 字节随机），`sha256` 入 agentsbb DB，明文交璇玑 `XUANGENE_AGENTSBB_APP_SECRET`；保留旧值回滚 | 按 A2 SOP 执行；`verify` 记录（不记录明文） |
| B3 | 测试账号 | 提供一个已绑定 UniHub 的测试账号（取 `kf_unihub_identity.unihub_user_id`，或 UniHub userId 可登录测试账号）；如需多设备/多用户场景再给 2–3 个 | 测试账号标识与获取方式（经受控通道） |
| B4 | 凭据传递方式 | 确认测试/预发/生产凭据各自交付渠道（secret manager / 受控临时文件），执行人有权读取 | 通道说明 + 接收人清单 |
| B5 | agentsbb 统一身份登录环境变量 | **配置人**：staging 由 staging 部署负责人按 C1 配置并演练；生产由运维在 C5 发布窗口配置并重启。**必填**（简化授权码流）：`UNIHUB_APP_ID`、`UNIHUB_CLIENT_SECRET`（secret 通道交付，严禁下发前端/CLI）、`UNIHUB_OIDC_REDIRECT_URI`（`https://<agentsbb-host>/api/auth/unihub/callback`，必须与 UniHub 后台登记白名单**逐字一致**）；**可选**：`UNIHUB_EXCHANGE_URL`（默认 `https://unihub.quukk.com/api/apps/login/exchange`）、`UNIHUB_LOGIN_URL`（默认 `https://unihub.quukk.com/login`）；**犇马断言启用时**另配 `BENMA_ASSERT_SECRET`（不落库；未设会由 `JWT_SECRET` 派生，生产建议显式设置）。 | 核对变量已配置（不打印值）；staging/生产 `GET /api/auth/unihub/start` 返回 302 到 UniHub 登录页且非 `login_error=oidc_not_configured`；`/api/auth/unihub/callback` 路由存在（非 404）；`UNIHUB_OIDC_REDIRECT_URI` 与 UniHub 后台登记逐字核对；记录配置时间/执行人 |

## C. 环境与发布（负责人：运维/用户；研发配合）

| # | 事项 | 需要确认/动作 | 交付/验收 |
| --- | --- | --- | --- |
| C1 | Staging agentsbb | 提供 staging server URL、DB 访问方式（VPN/跳板/临时凭据）与当前部署 commit/tag；确认是否已含 `feat/unified-identity-20261204` | 联调前可执行 init/last_used_at 核验与 SQL 核对（见 A1A4 §0.3） |
| C2 | Staging 璇玑/代理对接 | 提供璇玑 staging 及 `/api/kf/im/token` 对接人（小王/小丁）、联调窗口 | 对接人与时间确认 |
| C3 | 线上部署确认 | 提供线上 agentsbb 部署 commit/tag；核对是否包含统一身份分支；用核对 SQL：`SELECT app_id, external_user_id, claw_user_id, created_at FROM claw_app_identities WHERE app_id='unihub' ORDER BY created_at DESC LIMIT 5;`（有 UUID 形式的 external_user_id 说明已被 UniHub 登录写过） | 部署 commit + SQL 截图/结论 |
| C4 | 生产 SQL 审批 | 生产库 `claw_app_clients(app_id='unihub')` 的 INSERT/UPDATE（provision/rotate/rollback）及 `rate_per_min` 调整需审批；staging 先演练 | 审批记录（窗口/执行人/回滚人/变更项） |
| C5 | 发布窗口 | 若线上不含 unified-identity，需审批合入 8 个统一身份提交（PR：`feat/rc-hub-server-a1`）并安排发布窗口；发布后回归注册/登录/扫码/验证码/犇马断言/UniHub 回调/session/init | 窗口确认 + 发布/回归记录 |
| C6 | 联调验收 | 配合 POC（P1/P2/P7 等）与上线联调；准备 staging 联调脚本/证据采集；异常排查联系人 | 联调记录（首次/重复/并发幂等、token 与 UniHub 登录一致、在线不被顶） |

## D. 产品口径（负责人：用户/小王 → 研发）

| # | 事项 | 需要确认/动作 | 交付/验收 |
| --- | --- | --- | --- |
| D1 | 大客户 QPS/用户规模 | 大客户预计活跃用户数 `U`、冷启动/每分钟 init 次数 `c`、可接受错误率与峰值窗口；按契约 §8 公式算 `rate_per_min` | 数值给了即可落 `UPDATE claw_app_clients SET rate_per_min=... WHERE app_id='unihub'`（改库生效，无需发版） |
| D2 | 能力边界 | 是否要求按外部用户限流/分布式限流（可选 2–3d）；是否要求零停机双 secret 轮换（可选 0.5–1d）；跨机多设备同时在线是否强需求（决定是否需 A2 工单） | 是否立项的明确结论 |
| D3 | token 失效恢复口径 | 确认接受「常规路径不自动重签，仅受控 rotate-token（设计见契约 §5，POC 后实现）」；POC 需实测融云重复 `getToken` 行为 | 口径确认与 POC 排期 |

## 最小阻塞顺序（建议）

1. **立即**：A2 多设备/同步、A5 webhook、C1/C2 staging、B3 测试账号、D1 用户规模 → 解锁 staging POC。
2. **随后**：C3 线上 commit 核对 + C4/C5 审批窗口 → 解锁 `feat/rc-hub-server-a1` 发布与生产供应。
3. **持续**：A3/A4/A6/A7 融云侧工单与配置（并行等待，不阻塞 POC 基本链路）。
