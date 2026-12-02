package rongcloud

// 服务端直调 LLM 的「逐个推荐角色」快速路径。
//
// 背景：setup 推荐一直走「服务端 → 融云 command → 主持设备 → agent 回合 → 回包」
// 的链路，一批 3 个角色要等设备端一次完整 LLM 回合（2026-12-02 线上实测
// deviceMs 19.6–51.6s，偶发 57/60s 超时）。而推荐角色是纯文本生成任务，不需要
// 设备上的 agent 能力——服务端本来就有内部 LLM 层（pkg/llm，chat 自动标题同源）。
//
// 这里把它改成：一次只要 1 个角色（带上本批已生成的名字防重复），出一个就落库 +
// emit 一张累计 setup_prompt(roles) 卡。前端/小程序的投影是「新卡覆盖旧卡」，
// 累计 payload 让它们零改动地逐个追加显示；第一个角色 1–3 秒就出现。
//
// 兜底：第一个角色就失败（网关不可用/输出不合法）时返回 false，调用方原样走
// 设备端整批路径——行为与改造前完全一致，不引入新的失败面。
// 开关：env CLAW_SETUP_RECOMMEND_VIA_LLM=0|false|off 关闭，缺省开启。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/llm"
)

// llmRoleStreamTimeout 是单个角色的 LLM 调用上限。一次 completion 只产出
// 「名字 + 120 字人设」约 150 字，正常 1–3s；冷网关/限流给到 12s，超了就认输
// （已出的角色照常生效，剩余的交给兜底）。
const llmRoleStreamTimeout = 12 * time.Second

// llmRolePromptMaxRunes 是 role_prompt 落库前的硬上限（rune 口径）。产品口径
// 120 字（运营提示词里约束），这里只做防滥用截断，不是质量校验。
const llmRolePromptMaxRunes = 400

// llmRoleNameMaxRunes 同上，角色名 2–6 字口径，硬上限放宽到 24。
const llmRoleNameMaxRunes = 24

// setupRecommendViaLLM 读环境开关。缺省开启：MULTICA_LLM_* 未配置的部署
// （client 未 Enabled）本来就进不了快速路径，env 只是给运维留一个不重启改代码
// 的关闸。
func setupRecommendViaLLM() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLAW_SETUP_RECOMMEND_VIA_LLM"))) {
	case "0", "false", "off":
		return false
	default:
		return true
	}
}

// llmRoleStreamInput 是逐个推荐的单次输入。
type llmRoleStreamInput struct {
	Topic                string
	Goal                 string
	RecommendationPrompt string
	// BatchSize 是本批角色总数（写进提示词，让模型知道批次规模）。
	BatchSize int
	// Index 是本批第几个角色（0-based）。speaking_order 直接采用它，不信任
	// 模型回的数字——服务端保证 0..N-1 连续，与设备端路径的产物形状一致。
	Index int
	// ExistingNames 是「本批已生成 + 续推历史」的角色名，拼进提示词防重复。
	ExistingNames []string
}

// llmStreamedRole 是解析后的单个角色，字段名与设备端 payload 对齐（role_id /
// role_name / role_prompt / speaking_order），落库与 emit 复用同一套下游。
type llmStreamedRole struct {
	RoleID        string `json:"role_id"`
	RoleName      string `json:"role_name"`
	RolePrompt    string `json:"role_prompt"`
	SpeakingOrder int    `json:"speaking_order"`
}

// buildLLMRoleStreamPrompt 构造单角色生成的 system/user 提示词。运营在管理端配
// 的 RecommendationPrompt 领衔（与设备端路径同源，见
// buildRoleRecommendPrompt 的 CLI 侧对应物），输出契约由这里钉死。
func buildLLMRoleStreamPrompt(in llmRoleStreamInput) (string, string) {
	system := "你是多智能体圆桌讨论的角色设计师。你只输出一个 JSON 对象，不输出任何解释、markdown 代码块或其他文字。"

	var b strings.Builder
	if p := strings.TrimSpace(in.RecommendationPrompt); p != "" {
		b.WriteString(p)
		b.WriteString("\n\n")
	}
	b.WriteString(fmt.Sprintf(
		"为下面的讨论设定设计第 %d 个讨论角色（本批共 %d 个）。\nTopic：%s\n",
		in.Index+1, in.BatchSize, strings.TrimSpace(in.Topic)))
	if g := strings.TrimSpace(in.Goal); g != "" {
		b.WriteString("Goal：" + g + "\n")
	}
	if len(in.ExistingNames) > 0 {
		b.WriteString("\n本批已有的角色（立场必须与它们互斥，名字不得重复）：\n")
		for i, name := range in.ExistingNames {
			fmt.Fprintf(&b, "%d. %s\n", i+1, name)
		}
	}
	b.WriteString(`
要求：
- role_name：2-6 个中文字，一眼能看出立场差异。
- role_prompt：第二人称「你是……」的一段连续话，不超过 120 字：写清固定立场（可被反驳的一句话）、关注的 2-3 个具体问题、每轮必须完成的动作、发言篇幅上限。不写小标题、不分点、不换行。
- 只设计角色本身：不替角色发言，不输出讨论内容。
只输出这个 JSON 对象：{"role_name":"...","role_prompt":"...","speaking_order":` + fmt.Sprint(in.Index) + `}`)
	return system, b.String()
}

// extractJSONObject 从模型输出里抠出第一个完整 JSON 对象。容忍 ```json 围栏和
// 前后缀闲话——网关不一定守约。
func extractJSONObject(content string) ([]byte, bool) {
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil, false
	}
	return []byte(content[start : end+1]), true
}

// llmRecommendOneRole 调一次内部 LLM 层生成一个角色。返回的 role map 与设备端
// payload 同形（无 role_id——由调用方生成；无 node_id——由 assignRoleNodes 补）。
// 名字与本批已有角色撞车时重试一次，仍撞就接受（前端还有 seenRoleNames 跨批去重）。
func llmRecommendOneRole(ctx context.Context, client *llm.Client, in llmRoleStreamInput, logger *slog.Logger) (map[string]interface{}, error) {
	system, user := buildLLMRoleStreamPrompt(in)
	for attempt := 0; ; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, llmRoleStreamTimeout)
		content, err := client.GenerateText(callCtx, "", system, user)
		cancel()
		if err != nil {
			return nil, err
		}
		raw, ok := extractJSONObject(content)
		if !ok {
			if attempt == 0 {
				logger.Warn("rongcloud: setup 推荐角色(llm) 输出无 JSON，重试一次",
					"index", in.Index, "len", len(content))
				continue
			}
			return nil, fmt.Errorf("llm: role output has no JSON object")
		}
		var parsed llmStreamedRole
		if err := json.Unmarshal(raw, &parsed); err != nil {
			if attempt == 0 {
				logger.Warn("rongcloud: setup 推荐角色(llm) JSON 解析失败，重试一次", "index", in.Index, "error", err)
				continue
			}
			return nil, fmt.Errorf("llm: role output unparseable: %w", err)
		}
		name := strings.TrimSpace(parsed.RoleName)
		prompt := strings.TrimSpace(parsed.RolePrompt)
		if name == "" || prompt == "" {
			if attempt == 0 {
				logger.Warn("rongcloud: setup 推荐角色(llm) 字段缺失，重试一次", "index", in.Index)
				continue
			}
			return nil, fmt.Errorf("llm: role fields empty")
		}
		if runes(name) > llmRoleNameMaxRunes {
			name = truncate(name, llmRoleNameMaxRunes)
		}
		if runes(prompt) > llmRolePromptMaxRunes {
			prompt = truncate(prompt, llmRolePromptMaxRunes)
		}
		if attempt == 0 && duplicateName(name, in.ExistingNames) {
			// 名字撞车：带更强约束再要一次。
			logger.Warn("rongcloud: setup 推荐角色(llm) 名字与已有角色重复，重试", "index", in.Index, "name", name)
			continue
		}
		return map[string]interface{}{
			"role_name":      name,
			"role_prompt":    prompt,
			"speaking_order": in.Index,
		}, nil
	}
}

func duplicateName(name string, existing []string) bool {
	lower := strings.ToLower(name)
	for _, e := range existing {
		if strings.ToLower(strings.TrimSpace(e)) == lower {
			return true
		}
	}
	return false
}

func runes(s string) int { return len([]rune(s)) }

func truncate(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// newLLMRoleID 生成角色 id。confirm 校验只要求「回传的 role_id 能在推荐行里
// 找到」，设备端路径的 id 也由设备生成，这里同权。
func newLLMRoleID() string { return "role_" + uuid.NewString() }

// recommendSetupBatchViaLLM 是 recommendForSetupBatch 的逐个快速路径。返回
// true = 已产出至少一个角色并 emit（调用方直接结束）；false = 一个都没出
// （LLM 不可用/首角色失败），调用方落回设备端整批路径。
func (rt *discussionRuntime) recommendSetupBatchViaLLM(
	ctx context.Context,
	d DiscussionRecord,
	host roundtableHostConfig,
	discussionID string,
	attempt int,
	req setupRecommendRequest,
	recommendPrompt string,
	maxRoles int,
	candidates []string,
	appendOK bool,
	appendRec db.RongcloudRoleRecommendation,
	startedAt time.Time,
	logger *slog.Logger,
) bool {
	existing := make([]string, 0, 8)
	// appendRec.Roles 是 JSON 数组字节（与设备端 payload 同形），提取角色名防重复。
	var historyRoles []map[string]interface{}
	if appendOK {
		if err := json.Unmarshal(appendRec.Roles, &historyRoles); err == nil {
			for _, role := range historyRoles {
				if name := strings.TrimSpace(stringValue(role["role_name"])); name != "" {
					existing = append(existing, name)
				}
			}
		}
	}
	// expiresAt 一次算定，三张累计卡共用，避免逐个 emit 时过期时间漂移。
	expiresAt := time.Now().Add(recommendRolesTTL)
	recID := "roles_" + uuid.NewString()
	rolesAll := make([]map[string]interface{}, 0, maxRoles)
	emitted := 0

	for i := 0; i < maxRoles; i++ {
		roleStart := time.Now()
		role, err := llmRecommendOneRole(ctx, rt.llmAssist, llmRoleStreamInput{
			Topic:                d.Topic,
			Goal:                 d.Goal,
			RecommendationPrompt: recommendPrompt,
			BatchSize:            maxRoles,
			Index:                i,
			ExistingNames:        existing,
		}, logger)
		if err != nil {
			logger.Warn("rongcloud: setup 推荐角色(llm) 生成失败",
				"discussionId", discussionID, "index", i, "emitted", emitted, "error", err)
			if emitted == 0 {
				return false // 一个都没出：整批走设备端老路径。
			}
			break // 出了几个算几个：本批提前收束，剩余交给换一批。
		}
		role["role_id"] = newLLMRoleID()
		rolesAll = append(rolesAll, role)
		// 形态 B：每次传**累计全量**重分配——assignRoleNodes 尊重已合法分配的
		// node_id、给新角色补下一个空闲候选；逐个单独调会让所有角色撞同一台设备。
		if req.nodeIDsGiven {
			assignRoleNodes(rolesAll, candidates)
		}
		existing = append(existing, stringValue(role["role_name"]))

		rolesJSON, _ := json.Marshal(rolesAll)
		// 首个角色建推荐行（insertSetupRecommendation 幂等，内部吞错返回 id）；
		// 后续角色逐个 append——一次推荐的收尾落法与整批路径同构。
		if emitted == 0 {
			recID = rt.insertSetupRecommendation(ctx, d, host, recID, rolesJSON, expiresAt)
		} else if _, persistErr := rt.queries.AppendRongCloudRoleRecommendationRoles(ctx, db.AppendRongCloudRoleRecommendationRolesParams{
			RecommendationID: recID,
			Column2:          rolesJSON,
			ExpiresAt:        pgtype.Timestamptz{Time: expiresAt, Valid: true},
		}); persistErr != nil {
			logger.Warn("rongcloud: setup 推荐角色(llm) 落库失败，停止本批",
				"discussionId", discussionID, "index", i, "error", persistErr)
			return emitted > 0
		}
		emitted++
		logger.Info("rongcloud: setup 推荐角色(llm) 第 i 个产出",
			"discussionId", discussionID, "index", i, "roleMs", time.Since(roleStart).Milliseconds())

		// emit 一张**累计**卡：前端投影「新卡覆盖旧卡」，payload 全集让所有端
		// 零改动地逐个追加显示。幂等键带 :attempt:seq，不与整批卡的键冲突。
		cards := make([]map[string]interface{}, 0, len(rolesAll))
		for _, role := range rolesAll {
			cards = append(cards, map[string]interface{}{
				"role_id":          stringValue(role["role_id"]),
				"roleName":         stringValue(role["role_name"]),
				"roleInstructions": stringValue(role["role_prompt"]),
				"nodeId":           stringValue(role["node_id"]),
				"selected":         true,
			})
		}
		// emit 前再确认讨论还停在 configuring（逐个生成期间用户可能确认/取消）。
		current, err := rt.repo.Get(ctx, discussionID)
		if err != nil || current.Status != DiscussionStatusConfiguring {
			logger.Info("rongcloud: setup 推荐角色(llm) 中断 —— 讨论状态已推进",
				"discussionId", discussionID, "emitted", emitted)
			return true
		}
		if err := rt.emitSetupPrompt(ctx, current, setupStepRoles, map[string]interface{}{
			"step":             setupStepRoles,
			"prompt":           "我为这个议题推荐了这些角色，勾选要参与讨论的角色并分配伙伴：",
			"roles":            cards,
			"recommendationId": recID,
			"expiresAt":        expiresAt.UnixMilli(),
			"attempt":          attempt,
		}, setupPromptIdemPrefix+setupStepRoles+":"+discussionID+":"+intStr(attempt)+":"+intStr(i)); err != nil {
			logger.Warn("rongcloud: setup 推荐角色(llm) emit 失败", "discussionId", discussionID, "index", i, "error", err)
		}
	}

	logger.Info("discussion: setup 角色推荐成功",
		"discussionId", discussionID,
		"attempt", attempt,
		"append", req.appendMode,
		"roles", emitted,
		"candidates", len(candidates),
		"via", "llm-stream",
		"totalMs", time.Since(startedAt).Milliseconds())
	rt.touchSetup(ctx, discussionID)
	return true
}
