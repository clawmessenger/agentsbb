# claw_app_clients（app_id=unihub）供应、轮换与回滚 SOP（rc-hub · A2）

> 2026-12-22 · 研发工程师小英 · 配合脚本 `scripts/claw-app-client.sh`（自测 `scripts/claw-app-client.test.sh`）。
> 相关契约见 `docs/engineering/2026-12-22-claw-app-session-init-contract.md`。

## 1. 目标与安全红线

- 为璇玑（`app_id='unihub'`）在 agentsbb 的 `claw_app_clients` 表供应/轮换应用凭据，供 `X-App-Id` + `X-App-Secret` 调 `/api/claw/app/session/init` 等接口。
- **明文 secret 永不入库、不入仓、不进工单/聊天/群消息/截图/日志**：
  - 库里只存 `sha256(secret)` 的 hex（64 位小写）；
  - 明文只交付一次：经 secret manager 交给璇玑 server 的 `XUANGENE_AGENTSBB_APP_SECRET`（部署环境变量/密文），旧值在 secret manager 保留用于回滚；
  - 不把明文写进仓库内文件（脚本 stdout 重定向目标必须在仓库外，如 `/run/secrets/...` 或 secret manager 临时导入管道，权限 600）。
- 生产 DB 变更需用户/运维审批；**先在 staging 演练**再上生产。

## 2. 现状与重要语义

- 表结构（`server/migrations/614_claw_app_clients.up.sql`）：

  | 列 | 说明 |
  | --- | --- |
  | `app_id` | 主键 |
  | `app_secret_hash` | `sha256(secret)` hex（单值，**无滚动双 secret**） |
  | `name` | 展示名（默认 `xuangene`） |
  | `status` | `active` / `disabled`；鉴权先看它 |
  | `rate_per_min` | 应用维度限流，默认 120；改库即生效（评估见契约文档 §8） |
  | `last_used_at` | 成功调用 init/web-login-ticket 后更新（best-effort） |

- **鉴权每次请求实时读库**：执行 `UPDATE` 后立即生效，无需重启 agentsbb server。
- **轮换是原地替换单个 hash**：`UPDATE claw_app_clients SET app_secret_hash=...`。旧 secret 在 UPDATE 提交那一刻立即失效（无过渡期）。若需要零停机双 secret，需另加 schema/校验逻辑（可选 0.5–1d 任务，本次不做）。
- 注意：`614` 迁移文件注释里「新建一行、旧行置 revoked」的描述与实际表结构（`app_id` 主键、单 hash、无 revoked 状态）不符；实际以代码和脚本为准（原地 `UPDATE`），不要尝试为同一个 `app_id` 插第二行。

## 3. 前置条件

| 项 | 要求 |
| --- | --- |
| 执行人权限 | 目标环境 PostgreSQL 连接串 `DATABASE_URL`（staging 与生产分别执行，禁止混用） |
| 工具 | `psql`；生成/哈希需要 `openssl`（或 `/dev/urandom` + `sha256sum`） |
| 审批 | 生产执行前拿到用户/运维审批（变更窗口 + 执行人 + 回滚人） |
| 消费端协调 | 璇玑 server 部署人确认 `XUANGENE_AGENTSBB_APP_SECRET` 的更新方式与窗口（新 secret 与 agentsbb UPDATE 必须同步切换，允许短暂失败重试） |
| 仓库位置 | 脚本在仓库内，但 `DATABASE_URL` 与明文 secret 不出现在仓库文件/命令行历史 |

## 4. 脚本用法

脚本：`scripts/claw-app-client.sh`（POSIX bash；stdout 仅在 provision/rotate 成功时输出一次明文 secret，所有提示走 stderr；SQL 通过 `psql` 变量绑定，secret 本身不进 SQL）。本地自测（stub psql，无需数据库）：

```bash
bash scripts/claw-app-client.test.sh
```

约定：

- `provision`：写新行时使用 `--name`/`--rate-per-min`（缺省 `xuangene`/120）；行已存在且 active 默认复用、不写库。
- `rotate`：**只更新显式传入的字段**——不带 `--name` 不改现有 `name`，不带 `--rate-per-min` 不改现有 `rate_per_min`（避免环境默认值覆盖生产配置）；无论是否带参都会更新 `app_secret_hash` 与 `updated_at`。
- `rollback`：要求目标行存在且 `status=active`，否则拒绝（不执行 UPDATE）。

### 4.1 核验（只读）

```bash
DATABASE_URL='postgres://...' APP_ID=unihub scripts/claw-app-client.sh verify
```

等价 SQL：

```sql
SELECT app_id, name, status, rate_per_min, last_used_at
  FROM claw_app_clients
 WHERE app_id = 'unihub';
SELECT count(*) AS identities
  FROM claw_app_identities
 WHERE app_id = 'unihub';
```

预期：`unihub` 行存在、`status='active'`、`rate_per_min` 符合 §6 评估值；`last_used_at` 在联调后非空。可加查 hash 长度：

```sql
SELECT app_id, name, status, rate_per_min,
       (length(app_secret_hash) = 64) AS hash_len_ok,
       last_used_at
  FROM claw_app_clients
 WHERE app_id = 'unihub';
```

### 4.2 首次供应（已有 active 行默认复用，不写库）

```bash
# 建议把 stdout 直接交给 secret manager / 权限 600 的仓库外临时文件
DATABASE_URL='postgres://...' APP_ID=unihub \
  scripts/claw-app-client.sh provision --name xuangene --rate-per-min 10000 \
  > /run/secrets/unihub_app_secret.new
chmod 600 /run/secrets/unihub_app_secret.new
```

- 脚本先查行：
  - 已存在且 `active` → 复用，不写库、不输出 secret，退出 0；
  - 已存在但不是 `active` → 报错退出，不覆盖（需人工确认状态后显式修复）；
  - 不存在 → 生成 32 字节随机 secret（64 位 hex），计算 `sha256` hex，`INSERT ... ON CONFLICT DO NOTHING`，成功才把明文 secret 输出到 stdout 一次。
- 插入 SQL（脚本实际执行，hash 为参数）：

  ```sql
  INSERT INTO claw_app_clients (app_id, app_secret_hash, name, status, rate_per_min)
  VALUES ('unihub', '<sha256hex>', 'xuangene', 'active', 10000)
  ON CONFLICT (app_id) DO NOTHING
  RETURNING app_id;
  ```

- 交付：把 secret 写入 secret manager / 璇玑部署环境 `XUANGENE_AGENTSBB_APP_SECRET`，删除临时明文（若落过临时文件；`shred`/安全删除按运维规范）。
- 核验：`verify`；确认 `status='active'`、`length(app_secret_hash)=64`；staging 可立即发一次 init 确认 `last_used_at` 更新。

### 4.3 轮换（单 hash，旧 secret 立即失效）

适用：secret 疑似泄露、人员变动、定期轮换或需调整 `rate_per_min`。**先约定窗口**（璇玑发布新 secret 与执行 UPDATE 尽量贴近；期间旧/新不匹配的调用会 401，可重试）。

```bash
# 1) 可选：把旧 secret 从 secret manager 取到仓库外权限 600 文件，供回滚
#    （旧 secret 必须已在 secret manager 保留；不要写进仓库）

# 2) 仅轮换 secret（不动现有 name / rate_per_min）
DATABASE_URL='postgres://...' APP_ID=unihub \
  scripts/claw-app-client.sh rotate \
  > /run/secrets/unihub_app_secret.new

# 需要同时调整 name / rate_per_min 时才显式带参：
#   scripts/claw-app-client.sh rotate --name xuangene --rate-per-min 10000
chmod 600 /run/secrets/unihub_app_secret.new
```

- 脚本先确认行存在且 `status=active`；生成新 32 字节 secret → 新 hash → `UPDATE ... SET app_secret_hash=:'hash', updated_at=now() [, name=:'name'] [, rate_per_min=:rate] WHERE app_id=:'app_id' RETURNING app_id`（方括号内仅在显式传 `--name` / `--rate-per-min` 时才出现，不会用环境默认值覆盖现有值）；`RETURNING` 命中后才输出新 secret 到 stdout 一次。
- 立即把新 secret 更新到璇玑 server 的 `XUANGENE_AGENTSBB_APP_SECRET` 并重启/滚动发布（以能生效的部署方式为准）。
- 验证：`verify`；调一次 init 看 200 与 `last_used_at` 更新；确认旧 secret 调 init 返回 401 `应用凭据无效`。

### 4.4 回滚（恢复旧 hash）

前置：旧 secret 仍在 secret manager 可取得。立即执行，使库内 hash 切回旧值，同时把璇玑侧 secret 切回旧值：

```bash
# 从文件或 stdin 读入旧明文 secret（脚本只算 hash 写入，不打印）
DATABASE_URL='postgres://...' APP_ID=unihub \
  scripts/claw-app-client.sh rollback /run/secrets/unihub_app_secret.old

# 或：
printf '%s\n' "$OLD_SECRET" | DATABASE_URL='postgres://...' APP_ID=unihub \
  scripts/claw-app-client.sh rollback -
```

- 脚本先确认行存在且 `status=active`（不存在或非 active 直接拒绝、不执行 UPDATE）；对输入 trim 后计算 `sha256` hex，执行 `UPDATE claw_app_clients SET app_secret_hash=:'hash', updated_at=now() WHERE app_id=:'app_id' RETURNING app_id`；成功打印提示到 stderr（stdout 不输出 secret）；若行不存在/未更新则失败退出。
- 回滚后再 `verify` 并做一次 init 冒烟；确认新 secret 已失效（401）。

## 5. Staging 演练与生产执行清单

### Staging（先做并留记录）

- [ ] 确认 `DATABASE_URL` 指向 staging，审批/记录执行人。
- [ ] `verify` 记录初始状态；若不存在则 `provision`（默认 rate 可先用 staging 约定值），按 §4 交付 secret 给 staging 璇玑。
- [ ] staging 调 `POST /api/claw/app/session/init`（`X-App-Id: unihub` + 新 secret，body `{"externalUserId":"<测试 UniHub userId>"}`）返回 200，记录 `last_used_at` 变化与 `userId`/token 复用表现（不记录 secret/token）。
- [ ] 用旧 secret（若有）验证 401；`rotate` 演练一次并切换消费端 secret，确认 200；`rollback` 或再次 `rotate` 恢复目标值；`verify` 留档。
- [ ] 明文临时文件已清理，secret 已在 secret manager，仓库 `git status` 干净（无 secret/临时文件）。

### 生产（审批后）

- [ ] 审批单：环境、`app_id=unihub`、变更是 provision/rotate/rollback、目标 `rate_per_min`、执行窗口、执行人、回滚人、璇玑侧对接人。
- [ ] 确认 `DATABASE_URL` 指向生产；备份/记录当前行（不算 secret，可记录 `app_secret_hash` 前缀或 `updated_at`；不记录明文）。
- [ ] 按 §4.2/§4.3/§4.4 执行；执行输出中不打印 secret（除 provision/rotate 的 stdout 导入 secret manager 的受控管道）。
- [ ] 同步更新璇玑生产 `XUANGENE_AGENTSBB_APP_SECRET` 并滚动发布；`verify` + 生产 init 冒烟（用低风险测试账号，不刷大客户流量）；观察 401/429/`last_used_at`。
- [ ] 旧 secret 在 secret manager 保留到确认稳定（建议 ≥7 天或按安全策略）；之后按密钥轮换策略退役。

## 6. 常见故障与处置

| 现象 | 可能原因 | 处置 |
| --- | --- | --- |
| init 401 `应用凭据无效` | secret 未同步/轮换时两端错位/app_id 非 `unihub` | 核对璇玑 secret 与库内 hash 对应同一个明文；必要时 §4.4 回滚或重新 `rotate` 后同步；不要重试风暴（检查客户端退避） |
| init 403 `应用凭据已停用` | 行 `status` 非 `active`，或璇玑错误 app_id 命中停用行 | `verify` 查看行状态；按审批修复状态；不要用脚本强行覆盖 |
| init 429 | `rate_per_min` 低于实际峰值（多副本共同分担时按 §8 估算） | 读 `Retry-After:60` 退避；按审批 `UPDATE`/`rotate --rate-per-min` 调高；检查璇玑 server 是否做了缓存 + single-flight（禁止每条消息调 init） |
| 轮换后部分请求 401 | 璇玑多实例滚动发布中旧 secret 仍存活 | 加快滚动发布；短暂容忍可重试；若窗口不可接受，排期评估双 secret 方案 |
| `last_used_at` 长时间不变 | 未实际调用成功/请求被 401/429 挡在前面 | 先用 `verify` 查行状态，再做一次受控冒烟；检查客户端缓存是否过长 |

## 7. 待办/可选（不在本次范围）

- 零停机双 secret（增加 `previous_secret_hash` + 过期时间或独立表）：0.5–1d，需另立任务。
- 大客户 QPS 口径确认后更新 `rate_per_min`（依赖用户/小王给数值，公式见契约文档 §8）。
- 若未来按外部用户限流/分布式限流：2–3d 可选任务。
