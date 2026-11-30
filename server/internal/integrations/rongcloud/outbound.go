package rongcloud

import "encoding/json"

func encodeTextContent(text string) string {
	b, _ := json.Marshal(textContent{Content: text})
	return string(b)
}

// encodeOpsTextContent 是运维对话私聊的信封：设备端 CLI 的私聊入口解析
// `{content, opsAgent}`（见 agentsbb-cli ops-scope.ts），opsAgent 是「用户从
// 哪个智能体的运维面板进来」的入口提示 —— 设备端靠它做两件事：把【运维对象】
// 钉进本轮提示词，以及把会话键按「对端 + 入口 agent」分桶（运维会话按 agent
// 隔离，不再同机共享一条）。opsAgent 为空时等价于 encodeTextContent。
func encodeOpsTextContent(text, opsAgent string) string {
	b, _ := json.Marshal(opsTextContent{Content: text, OpsAgent: opsAgent})
	return string(b)
}

// groupDismissedContent 是解散通知的正文。只带 groupId：收到了就按这个 id 摘会话，
// 不信任任何其它字段（也不带群名，避免乱序消息把已解散群的旧信息写回）。
type groupDismissedContent struct {
	GroupID string `json:"groupId"`
}

func encodeGroupDismissedContent(groupID string) string {
	b, _ := json.Marshal(groupDismissedContent{GroupID: groupID})
	return string(b)
}

// 群成员变更的「系统通知」信封。
//
// 沿用项目里 __sys_notify__ / opsAgent 的做法：消息仍是内置 RC:TxtMsg（老端照旧
// 显示成一句普通文本、会话列表照旧生成），只在 content JSON 里多挂一个
// __group_notice__ 对象。认识它的端（web）渲染成居中的系统气泡并按 kind 处理，
// 不认识的端（旧版 web / 小程序 / App）把它当普通文本，行为不回退。
//
// 为什么不用独立 objectName：自定义类型在客户端没 registerMessageType 时会被
// 融云丢弃或显示成「未知消息」，建群/加人后会话列表可能不再生成 —— 那是比
// 「提示长得像普通气泡」严重得多的回归。
//
// kind 取值：
//   - invite       建群/邀请新成员（发群里，含新成员）
//   - removed_self 被移除者本人收到（私聊；他被踢后已不在群里，群消息到不了他）
//   - removed_other 群内其余成员收到（群消息）
//
// operatorId 是操作者融云 id；operatorName 是尽力查到的展示名（可能为空，前端
// 用成员资料再兜底）。text 是已拼好的中文正文，作为不认识 kind 的端/语言的兜底。
const groupNoticeEnvelopeKey = "__group_notice__"

type groupNoticeEnvelope struct {
	Kind         string `json:"kind"`
	GroupID      string `json:"groupId"`
	OperatorID   string `json:"operatorId,omitempty"`
	OperatorName string `json:"operatorName,omitempty"`
	TargetName   string `json:"targetName,omitempty"`
}

// encodeGroupNoticeTextContent 生成一条带系统通知信封的 RC:TxtMsg content。
// 结构兼容原有 textContent：`content` 字段照旧是那句人话，老端解析不受影响。
func encodeGroupNoticeTextContent(text string, notice groupNoticeEnvelope) string {
	b, _ := json.Marshal(struct {
		Content string `json:"content"`
		GroupNotice groupNoticeEnvelope `json:"__group_notice__"`
	}{Content: text, GroupNotice: notice})
	return string(b)
}
