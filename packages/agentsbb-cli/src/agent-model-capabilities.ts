// 设备端「模型目录来源 × 模型注入方式」能力矩阵（单一事实源）。
//
// 为什么要有这张表：目录发现（panel 能不能看到模型）与模型注入（选了之后下一轮
// 是否真的生效）是两条独立链路，历史上每加一家 agent 都只改了一半 —— 出现过
// 「目录有内容但选了没用」和反过来「能注入却看不到目录」两种半残状态。这张表
// 把两件事钉在同一个地方：
//
//   * catalogSource  —— 目录从哪来：
//       'cli'        跑 agent 自己的列举子命令（AGENT_MODEL_LIST，model-catalog.ts）
//       'acp'        跑一次 ACP 握手拿 session/new 里的 models（acp-discovery.ts，
//                    启动参数表 agent-acp-providers.ts；对齐上游 Go exe 的
//                    discoverACPModels）
//       'control'    跑一次控制协议请求拿活目录（claude 的 list_models，
//                    claude-catalog.ts；对齐 claude_models.go）—— 它顶替静态表，
//                    因为静态表可能含眼前这个 CLI 跑不了的模型
//       'config'     读 agent 自己的配置文件 / probe 端点（model-providers.ts）
//       'static'     设备端内置的静态兜底目录（model-static-catalogs.ts）
//       'none'       不提供目录（面板显示解释文案，不是报错）
//   * modelInjection —— savedDefaultModel 如何作用到下一轮 CLI 调用：
//       'argv'        buildModelArgs 拼进命令行
//       'acp'         回合本身走 ACP：session/set_model 切换（acp-turn.ts，
//                     参数表 agent-acp-providers.ts 的 turn 字段）
//       'stdin-frame' 随 stdin 协议帧携带（目前只有 dsh 的 execute 帧）
//       'env'         子进程环境变量（codebuddy 的 CODEBUDDY_MODEL）
//       'none'        无法可靠注入 —— 这类 agent **绝不给目录**（设计 D：
//                     「选了没用」比「看不到」更糟）
//
// 证据来源逐家标注（Go 服务端权威实现 server/pkg/agent/*.go 的行号，以及本包
// agents.ts 的注入分支）。新加 agent 时必须先在这里登记，再动 AGENT_MODEL_LIST /
// buildModelArgs / model-static-catalogs.ts。

export type CatalogSource = "cli" | "acp" | "control" | "config" | "static" | "http" | "none";
export type ModelInjection = "argv" | "acp" | "stdin-frame" | "env" | "http-body" | "none";

export interface AgentModelCapability {
  /** 目录来源（可多路并集时写主要来源；并集细节见 model-catalog.ts）。 */
  catalogSource: CatalogSource;
  /** 模型注入方式。'none' = 不提供目录、不注入。 */
  modelInjection: ModelInjection;
}

export const AGENT_MODEL_CAPABILITIES: Readonly<Record<string, AgentModelCapability>> = {
  // claude：活目录来自控制协议的 `list_models`（claude_models.go:1-60：claude
  // 没有 --list-models，但 stream-json 控制通道会答这条请求，答案是**本机这个
  // 二进制对当前账号**能跑的清单）。探测失败才回落静态表（models.go:586-599）。
  // 注入：`--model` 收裸模型 id（claude_models.go:340-344），provider 前缀只是
  // 给前端分组的 anthropic（agents.ts buildModelArgs claude 分支剥掉）。
  claude: { catalogSource: "control", modelInjection: "argv" },

  // codex：目录走 ~/.codex/config.toml 的端点 probe（parseCodexConfig）；Go 的
  // debug models 输出裸 slug 且不全部可跑（model-providers.ts:17-19），不做静态。
  // 注入：`-c model_provider=<id> -m <slug>`（agents.ts:204-208）——静态目录会在
  // 配置缺失时注入一个不存在的 provider，所以 codex 刻意不给静态。
  codex: { catalogSource: "config", modelInjection: "argv" },

  // opencode：`opencode models` + 配置 declaredModels + 端点 probe 三路并集
  // （model-catalog.ts / parseOpencodeConfig）。注入：--model 必须带 provider
  // 前缀（models.go:348-353 ModelSelectorMustBeProviderQualified）。
  opencode: { catalogSource: "cli", modelInjection: "argv" },

  // codebuddy：目录走 agentsbb-provider.json（旧名文件兜底）端点 probe；probe 失败时用
  // codebuddyStaticModels 兜底（models.go:2974-2982）——但只在端点配置存在时
  // 才给：注入走 CODEBUDDY_MODEL（agents.ts agentRuntimeEnv），没有网关配置时
  // 该变量根本不会被设置，选了等于没选。
  codebuddy: { catalogSource: "config", modelInjection: "env" },

  // codearts：`codearts models --verbose`（与 opencode 同源输出）+ opencode 血统
  // 的 `~/.codeartsdoer/codearts_cli.json`（2026-11-17 补 config parser，本机实读
  // 6 个模型），两路并集。注入 `--model <id>`（codearts.go:86）。CLI 因缺 AK/SK
  // 失败时 config 仍能撑起面板 —— 这正是之前「有配置却空态」的根因。
  codearts: { catalogSource: "cli", modelInjection: "argv" },

  // deveco：`deveco models` 每行首个 token 是 `provider/model`
  // （deveco_models.go:20）+ 官方配置 `<cwd>/.deveco/deveco.jsonc` /
  // `~/.config/deveco/deveco.jsonc`（同 opencode 血统）；注入 `--model`
  // （deveco.go:105）。CLI 输出空时配置兜底。
  deveco: { catalogSource: "cli", modelInjection: "argv" },

  // openclaw：`openclaw models list --json` + 配置 + probe 并集（AGENT_MODEL_LIST /
  // parseOpenclawConfig）。注入：--model 整段路由（agents.ts 默认分支）。
  openclaw: { catalogSource: "cli", modelInjection: "argv" },

  // hermes：目录走 config.yaml 端点 probe（parseHermesConfig）**并集** ACP——
  // ACP 侧 `hermes acp` 的 session/new 才是它自己的完整清单（models.go:1520，
  // 带 HERMES_YOLO_MODE=1）。注入：`-m <slug> --provider <id>`（agents.ts:209-211）。
  hermes: { catalogSource: "acp", modelInjection: "argv" },

  // pi：`pi --list-models`（models.go:1232-1247 discoverPiModelsTable 的兜底路；
  // RPC 路是私有协议，设备端不做）。注入：--model 整段透传，按首斜杠拆反而是
  // 硬错误（agents.ts:220-225，pi.go:1001-1010）。
  pi: { catalogSource: "cli", modelInjection: "argv" },

  // omp：Go 按 builtin runtime 走 descriptor 的 ModelDiscovery（models.go:196-209），
  // 实际策略是 `omp models --json`（discoverOmpModels / parseOmpModels，
  // models.go:1352-1443）—— 不是 pi 的 `--list-models`，omp 对后者会报 unknown
  // flag 并以非 0 退出。2026-11-17 真机实跑该命令拿到 2 条 quukk/* 模型；
  // 设备端此前没登记这条命令，面板一直空态。注入同 pi 家族：--model 收整段
  // provider/id selector（Go parseOmpModels 把 selector 作为 Model.ID）。
  omp: { catalogSource: "cli", modelInjection: "argv" },

  // cursor-agent：`cursor-agent --list-models`（models.go:2604，行格式
  // `<id> - <label>`，`(default)` 标记即默认值），设备端目录用虚拟 provider
  // `cursor` 归组；注入 `--model <裸 id>`（cursor.go:1045
  // `args = append(args, "--model", opts.Model)`），buildModelArgs 剥前缀。
  // 旧注释「模型选择走 cursor 账户配置、不注入」与 Go 现状不符。
  "cursor-agent": { catalogSource: "cli", modelInjection: "argv" },

  // kimi：`kimi provider list --json`（2026-11 真机实测，exit 0）—— models 的
  // key 就是 `provider/model` 路由，逐项带 displayName，直接可映射。⚠️ 同一份
  // 输出里 providers.*.apiKey 是明文真实密钥，解析器只读 models 段（安全红线）。
  // 注入：`-m/--model` 收的正是这种 alias（`kimi --help` 自述 "LLM model alias"，
  // 默认值来自 config.toml 的 default_model），整段路由直接注入 —— 旧代码
  // 「kimi 一律不注入」是 ACP 目录时代的保守假设，已被 provider list 推翻。
  kimi: { catalogSource: "cli", modelInjection: "argv" },

  // reasonix：`reasonix acp`（参数见 reasonix.go:33 reasonixACPLaunchArgs）的
  // session/new 回报目录（models.go:1855）。注入：回合本身走 ACP，
  // session/set_model 原样传 modelId（reasonix.go:352）。
  reasonix: { catalogSource: "acp", modelInjection: "acp" },

  // dsh：`dsh --profile multica --list-models` 输出版本化 JSONL 的 models 帧
  // （dsh.go:436-479 discoverDshModels；profile 常量 dsh.go:19，设备端启动参数
  // 同款 —— agents.test.ts:277-279）。注入：模型随 stdin 的 execute 帧携带，
  // 协议字段就是 {provider,id} 形（dsh.go:36-40、111-117；agents.ts:2452-2465）。
  dsh: { catalogSource: "cli", modelInjection: "stdin-frame" },

  // kiro-cli：`kiro-cli acp` 的 session/new 回报目录（models.go:1868 +
  // agent-acp-providers.ts）。注入：回合走 ACP，session/set_model（kiro.go:327）。
  "kiro-cli": { catalogSource: "acp", modelInjection: "acp" },

  // agy（Antigravity）：`agy models` 本地枚举（models.go:2407-2425，MUL-3125）；
  // 输出是「id\tlabel」行、条目无 provider 字段（models.go:2427-2452），设备端
  // 用自造的 `agy` 前缀分组。注入：agy 1.0.6 起 --model 收目录里的裸 id。
  agy: { catalogSource: "cli", modelInjection: "argv" },

  // qodercli / qoderclicn：`--yolo --acp` 的 session/new 回报目录
  // （models.go:1915）。注入：回合走 ACP，session/set_model（qoder.go:310）。
  qodercli: { catalogSource: "acp", modelInjection: "acp" },
  qoderclicn: { catalogSource: "acp", modelInjection: "acp" },

  // traecli：`traecli acp serve --yolo` 的 session/new 回报目录
  // （models.go:667）。注入：回合走 ACP，session/set_model（traecli.go:323）。
  traecli: { catalogSource: "acp", modelInjection: "acp" },

  // grok：`grok models`（2026-11 真机实测，exit 0，人类可读文本）给出目录：
  // 连字符 id（`quukk-glm-5.2`）+ 裸 id（`grok-4.7`），头部 `Default model:` 行
  // 给默认值。wire 只认单斜杠，所以 parseGrokModelsList 把「第一个 `-` 前」当
  // provider（裸 id `grok-4.7` → `grok`+`4.7`；**不用白名单猜 `xai`**）；注入
  // `-m` 用 grokCliModelId 把路由转回连字符形状 —— 双射，round-trip 无损。
  // 已知展示局限：`grok-4.7` 在面板里显示为 `grok/4.7`，功能不受影响。
  grok: { catalogSource: "cli", modelInjection: "argv" },

  // qwen：无账号无关的 headless 目录（models.go:293-297 明确返回空）；设备端走
  // ~/.qwen/settings.json 端点 probe（parseQwenConfig）。注入：--model 裸 slug
  // （agents.ts:191-199）。
  qwen: { catalogSource: "config", modelInjection: "argv" },

  // qwenpaw：Go 判空是因为 ACP session/set_model 会写 agent.json（有副作用），
  // 但 headless 入口 `task -m provider/model` 是 session 级 override、不落盘，
  // 且 `qwenpaw models list` 报完整目录（2026-11-17 真机实测）。两条独立通道。
  qwenpaw: { catalogSource: "cli", modelInjection: "argv" },

  // mcode：`~/.minimax/config.yaml` 里 provider.models / custom_provider.models
  // 就是已配置目录；`mcode exec -m provider/model` 官方自述「override for this
  // Run only」（2026-11-17 真机 --help 确认）。Go 的 ACP set_model 限制同样
  // 不适用于 headless argv。
  mcode: { catalogSource: "config", modelInjection: "argv" },

  // zeroclaw：Go 侧因 ACP session/new 不报目录 + set_model 会写持久配置而判空
  // （models.go:325-331）——但设备端另有 **argv 注入** 通道：
  // `zeroclaw models list` 报已配置目录 + `agent -p <provider> --model <id>`
  // 真机实测生效（2026-11-17，0.8.7，注入后回「蓝鲸收到」）。两者不矛盾。
  zeroclaw: { catalogSource: "cli", modelInjection: "argv" },

  // dim：`dim acp` 的 session/new 回报 models.availableModels
  // （models.go:2988；需 OAuth 登录，失败回落手动填写）。注入：回合走 ACP，
  // set_config_option 抬权限 + session/set_model（dim.go:520-544）。
  dim: { catalogSource: "acp", modelInjection: "acp" },

  // superwagie（犇马）：本机 GUI 应用，没有可 spawn 的 CLI，目录与回合都走
  // 它的本地 HTTP 服务（opencode v2 API）。
  //   catalogSource "http" —— model-catalog.ts 调 POST /api/openchamber/control
  //     {action:"models.search"} 拿当前账号的活目录（favorites/recents 优先）。
  //   modelInjection "http-body" —— 选中模型以 {providerID,id} 写进
  //     POST /api/session 的 body（见 superwagie-turn.ts），等价于犇马 UI 的
  //     createSession({model})，只影响本次会话，不改 settings.json.defaultModel。
  superwagie: { catalogSource: "http", modelInjection: "http-body" },
};

// 未知 agent 名一律按「无目录、无注入」保守处理：宁缺毋滥，绝不猜参数。
const UNKNOWN: AgentModelCapability = { catalogSource: "none", modelInjection: "none" };

/** Capability lookup; unknown agent names degrade to the conservative default. */
export function agentModelCapability(agentName: string | undefined): AgentModelCapability {
  if (!agentName) return UNKNOWN;
  return AGENT_MODEL_CAPABILITIES[agentName] ?? UNKNOWN;
}
