package rongcloud

// 服务端直调 LLM 的「整批推荐角色」快速路径。
//
// 背景：setup 推荐一直走「服务端 → 融云 command → 主持设备 → agent 回合 → 回包」
// 的链路，一批角色要等设备端一次完整 LLM 回合（2026-12-02 线上实测 deviceMs
// 19.6–51.6s，偶发 57/60s 超时）。而推荐角色是纯文本生成任务，不需要设备上的
// agent 能力——服务端本来就有内部 LLM 层（pkg/llm，chat 自动标题同源）。
//
// 这里改成：**一次 completion 生成 3–5 个角色**（llmRoleBatchTarget），落库 +
// emit **一张**完整的 setup_prompt(roles) 卡，用户在卡上自己勾选要哪些。实测
// 快模型整批 1–3s；不再逐个生成——逐个推送会让部分前端产生多张累计卡堆积。
//
// 兜底：整批失败（网关不可用/输出不合法）时返回 false，调用方原样走设备端
// 整批路径——行为与改造前完全一致，不引入新的失败面。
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

// llmRoleBatchTarget 是一次生成的角色数：给用户 3–5 个候选自己挑。
const llmRoleBatchTarget = 5

// llmRoleBatchMinRoles 是整批最少可用角色数：少于这个数视为整批失败，
// 落回设备端路径（避免「只有 1 个可选」的残批）。
const llmRoleBatchMinRoles = 3

// llmRoleBatchTimeout 是整批一次 completion 的上限。5 个角色约 800–1000 token
// 输出，快模型正常 1–3s；给到 20s，超了就认输走兜底。
const llmRoleBatchTimeout = 20 * time.Second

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

// llmRoleBatchInput 是整批推荐的一次输入。
type llmRoleBatchInput struct {
	Topic                string
	Goal                 string
	RecommendationPrompt string
	// BatchSize 是本批要生成的角色数（写进提示词）。
	BatchSize int
	// ExistingNames 是「续推历史」的角色名，拼进提示词防重复。
	ExistingNames []string
}

// llmBatchedRole 是解析后的单个角色，字段名与设备端 payload 对齐（role_name /
// role_prompt），落库与 emit 复用同一套下游。
type llmBatchedRole struct {
	RoleName   string `json:"role_name"`
	RolePrompt string `json:"role_prompt"`
}

// buildLLMRoleBatchPrompt 构造整批生成的 system/user 提示词。运营在管理端配的
// RecommendationPrompt 领衔（与设备端路径同源），输出契约由这里钉死。
func buildLLMRoleBatchPrompt(in llmRoleBatchInput) (string, string) {
	system := "你是多智能体圆桌讨论的角色设计师。你只输出一个 JSON 数组，不输出任何解释、markdown 代码块或其他文字。"

	var b strings.Builder
	if p := strings.TrimSpace(in.RecommendationPrompt); p != "" {
		b.WriteString(p)
		b.WriteString("\n\n")
	}
	b.WriteString(fmt.Sprintf(
		"为下面的讨论设定一次设计 %d 个讨论角色供用户挑选，角色之间立场必须互斥、视角互补。\nTopic：%s\n",
		in.BatchSize, strings.TrimSpace(in.Topic)))
	if g := strings.TrimSpace(in.Goal); g != "" {
		b.WriteString("Goal：" + g + "\n")
	}
	if len(in.ExistingNames) > 0 {
		b.WriteString("\n已有的历史角色（新角色立场必须与它们互斥，名字不得重复）：\n")
		for i, name := range in.ExistingNames {
			fmt.Fprintf(&b, "%d. %s\n", i+1, name)
		}
	}
	b.WriteString(`
要求：
- role_name：2-6 个中文字，一眼能看出立场差异。
- role_prompt：第二人称「你是……」的一段连续话，不超过 120 字：写清固定立场（可被反驳的一句话）、关注的 2-3 个具体问题、每轮必须完成的动作、发言篇幅上限。不写小标题、不分点、不换行。
- 只设计角色本身：不替角色发言，不输出讨论内容。
只输出这个 JSON 数组（不要外层对象）：[{"role_name":"...","role_prompt":"..."},...]`)
	return system, b.String()
}

// extractJSONArray 从模型输出里抠出第一个完整 JSON 数组。容忍 ```json 围栏和
// 前后缀闲话——网关不一定守约。
func extractJSONArray(content string) ([]byte, bool) {
	start := strings.Index(content, "[")
	end := strings.LastIndex(content, "]")
	if start < 0 || end <= start {
		return nil, false
	}
	return []byte(content[start : end+1]), true
}

// extractJSONObject 保留给其他调用方/测试使用（老函数，行为不变）。
func extractJSONObject(content string) ([]byte, bool) {
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil, false
	}
	return []byte(content[start : end+1]), true
}

// llmRecommendRoleBatch 调一次内部 LLM 层生成整批角色。返回的 role map 与设备端
// payload 同形（无 role_id——由调用方生成；无 node_id——由 assignRoleNodes 补；
// speaking_order 由服务端按数组顺序回填 0..n-1）。输出不足 llmRoleBatchMinRoles
// 个、或有效角色名字撞车超过一半时视为失败（调用方落回设备端路径）。
func llmRecommendRoleBatch(ctx context.Context, client *llm.Client, in llmRoleBatchInput, logger *slog.Logger) ([]map[string]interface{}, error) {
	system, user := buildLLMRoleBatchPrompt(in)
	for attempt := 0; ; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, llmRoleBatchTimeout)
		content, err := client.GenerateText(callCtx, "", system, user)
		cancel()
		if err != nil {
			return nil, err
		}
		raw, ok := extractJSONArray(content)
		if !ok {
			if attempt == 0 {
				logger.Warn("rongcloud: setup 推荐角色(llm-batch) 输出无数组，重试一次", "len", len(content))
				continue
			}
			return nil, fmt.Errorf("llm: batch output has no JSON array")
		}
		var parsed []llmBatchedRole
		if err := json.Unmarshal(raw, &parsed); err != nil {
			if attempt == 0 {
				logger.Warn("rongcloud: setup 推荐角色(llm-batch) JSON 解析失败，重试一次", "error", err)
				continue
			}
			return nil, fmt.Errorf("llm: batch output unparseable: %w", err)
		}
		roles := make([]map[string]interface{}, 0, len(parsed))
		seen := make([]string, 0, len(parsed))
		for _, r := range parsed {
			name := strings.TrimSpace(r.RoleName)
			prompt := strings.TrimSpace(r.RolePrompt)
			if name == "" || prompt == "" {
				continue // 单个残缺角色丢弃，不拖垮整批。
			}
			if runes(name) > llmRoleNameMaxRunes {
				name = truncate(name, llmRoleNameMaxRunes)
			}
			if runes(prompt) > llmRolePromptMaxRunes {
				prompt = truncate(prompt, llmRolePromptMaxRunes)
			}
			if duplicateName(name, seen) || duplicateName(name, in.ExistingNames) {
				continue // 批内或与历史撞名：丢弃，宁缺毋滥。
			}
			seen = append(seen, name)
			roles = append(roles, map[string]interface{}{
				"role_name":   name,
				"role_prompt": prompt,
			})
		}
		if len(roles) < llmRoleBatchMinRoles {
			if attempt == 0 {
				logger.Warn("rongcloud: setup 推荐角色(llm-batch) 有效角色不足，重试一次",
					"parsed", len(parsed), "valid", len(roles))
				continue
			}
			return nil, fmt.Errorf("llm: batch only %d valid roles (want >= %d)", len(roles), llmRoleBatchMinRoles)
		}
		for i, role := range roles {
			role["speaking_order"] = i // 服务端保证 0..n-1 连续，不信任模型数字。
		}
		return roles, nil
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

// recommendSetupBatchViaLLM 是 recommendForSetupBatch 的整批快速路径。返回
// true = 已产出整批角色并 emit 一张卡（调用方直接结束）；false = 失败
// （LLM 不可用/输出不合法），调用方落回设备端整批路径。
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

	batchStart := time.Now()
	roles, err := llmRecommendRoleBatch(ctx, rt.llmAssist, llmRoleBatchInput{
		Topic:                d.Topic,
		Goal:                 d.Goal,
		RecommendationPrompt: recommendPrompt,
		BatchSize:            llmRoleBatchTarget,
		ExistingNames:        existing,
	}, logger)
	if err != nil {
		logger.Warn("rongcloud: setup 推荐角色(llm-batch) 整批失败，落回设备端路径",
			"discussionId", discussionID, "error", err)
		return false
	}

	for _, role := range roles {
		role["role_id"] = newLLMRoleID()
	}

	// 形态 B：整批一次分配——assignRoleNodes 给每个角色按候选顺序补 node。
	if req.nodeIDsGiven {
		assignRoleNodes(roles, candidates)
	}

	// 一次性落库，与设备端路径的收尾落法完全同构：续推时 **recommendation_id
	// 保持不变**（上一批已下发的 role_id 继续有效，confirm 校验零改动），新批
	// 角色追加进同一行；追加失败才退化成新建一行并把历史角色一并带上。
	expiresAt := time.Now().Add(recommendRolesTTL)
	rolesJSON, _ := json.Marshal(roles)
	recID := "roles_" + uuid.NewString()
	if appendOK {
		recID = appendRec.RecommendationID
		if _, aErr := rt.queries.AppendRongCloudRoleRecommendationRoles(ctx, db.AppendRongCloudRoleRecommendationRolesParams{
			RecommendationID: recID,
			Column2:          rolesJSON,
			ExpiresAt:        pgtype.Timestamptz{Time: expiresAt, Valid: true},
		}); aErr != nil {
			logger.Warn("rongcloud: setup 推荐角色(llm-batch) 续推追加失败，退化为新建推荐行",
				"discussionId", discussionID, "recommendationId", recID, "error", aErr)
			rolesJSON = mergeRecommendationRolesJSON(appendRec.Roles, rolesJSON)
			recID = rt.insertSetupRecommendation(ctx, d, host, recID, rolesJSON, expiresAt)
			if recID == "" {
				logger.Warn("rongcloud: setup 推荐角色(llm-batch) 落库失败，落回设备端路径",
					"discussionId", discussionID)
				return false
			}
		}
	} else {
		recID = rt.insertSetupRecommendation(ctx, d, host, recID, rolesJSON, expiresAt)
		if recID == "" {
			logger.Warn("rongcloud: setup 推荐角色(llm-batch) 落库失败，落回设备端路径",
				"discussionId", discussionID)
			return false
		}
	}

	// emit 前确认讨论还停在 configuring（生成期间用户可能确认/取消）。
	current, err := rt.repo.Get(ctx, discussionID)
	if err != nil || current.Status != DiscussionStatusConfiguring {
		logger.Info("rongcloud: setup 推荐角色(llm-batch) 中断 —— 讨论状态已推进",
			"discussionId", discussionID)
		return true
	}

	// 只 emit **本批**角色（与设备端路径同注释语义）：续推时库里那一行已经是
	// 好几批的合集，前端按同一 recommendationId 累积 —— 把全集再发一次会让前端
	// 把上一批角色重复插进清单。
	cards := make([]map[string]interface{}, 0, len(roles))
	for _, role := range roles {
		cards = append(cards, map[string]interface{}{
			"role_id":          stringValue(role["role_id"]),
			"roleName":         stringValue(role["role_name"]),
			"roleInstructions": stringValue(role["role_prompt"]),
			"nodeId":           stringValue(role["node_id"]),
			"selected":         true,
		})
	}
	// 只 emit 一张完整卡，幂等键不带序号（本 attempt 一张）。
	if err := rt.emitSetupPrompt(ctx, current, setupStepRoles, map[string]interface{}{
		"step":             setupStepRoles,
		"prompt":           "我为这个议题推荐了这些角色，勾选要参与讨论的角色并分配伙伴：",
		"roles":            cards,
		"recommendationId": recID,
		"expiresAt":        expiresAt.UnixMilli(),
		"attempt":          attempt,
	}, setupPromptIdemPrefix+setupStepRoles+":"+discussionID+":"+intStr(attempt)); err != nil {
		logger.Warn("rongcloud: setup 推荐角色(llm-batch) emit 失败", "discussionId", discussionID, "error", err)
	}

	logger.Info("discussion: setup 角色推荐成功",
		"discussionId", discussionID,
		"attempt", attempt,
		"append", req.appendMode,
		"roles", len(roles),
		"candidates", len(candidates),
		"via", "llm-batch",
		"llmMs", time.Since(batchStart).Milliseconds(),
		"totalMs", time.Since(startedAt).Milliseconds())
	rt.touchSetup(ctx, discussionID)
	return true
}
