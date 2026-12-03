package rongcloud

import (
	"strings"
	"testing"
)

// 群聊历史上下文「平衡方案」的测试：用户消息不再被 agent 的「自己上次发言」
// 锚点裁掉，agent 回复仍按锚点裁（保住接龙链条，避免模型把别人的立场复述成
// 自己的）。线上 2026-12-03：用户 11 点前布置的话被 dsh 连着几句发言的锚点
// 整段裁掉，agent 答非所问——这组测试钉住新口径。

// TestKeepUserTextWindow_OldUserTextSurvivesOwnAnchor：viewer A 最后一次发言在
// 轮 2。旧口径把轮 1 整轮丢掉（包括用户消息「问题一」）；新口径保留「问题一」，
// 但 A 在轮 1 的回复「甲一」仍按锚点裁掉（同轮 B 的回复也一并裁，因为整轮在
// 锚点之前）。
func TestKeepUserTextWindow_OldUserTextSurvivesOwnAnchor(t *testing.T) {
	history := relayTestHistory()

	window := relayHistoryWindowKeepUserText(history, "A", 3)

	assertRelayWindow(t, window, []string{
		"u:问题一", // 旧用户消息：保留
		"u:问题二", "A:甲二", "C:丙二",
		"u:问题三", "B:乙三", "C:丙三",
		"u:问题四", "B:乙四", "C:丙四",
	})
}

// TestKeepUserTextWindow_NoAnchorKeepsAllUserTexts：新入群成员 D 没有锚点，
// agent 回复取尾部 N 条（与旧口径一致），但所有轮次的用户消息都保留。
func TestKeepUserTextWindow_NoAnchorKeepsAllUserTexts(t *testing.T) {
	history := relayTestHistory()

	window := relayHistoryWindowKeepUserText(history, "D", 3)

	assertRelayWindow(t, window, []string{
		"u:问题一",
		"u:问题二",
		"u:问题三", "C:丙三",
		"u:问题四", "B:乙四", "C:丙四",
	})
}

// TestKeepUserTextWindow_LastSpeakerKeepsEmptyRounds：viewer C 自己就是最后一位
// 发言者，agent 回复只剩他那一条（窗口不退化），但轮 1/2/3 的用户消息仍全在。
func TestKeepUserTextWindow_LastSpeakerKeepsEmptyRounds(t *testing.T) {
	history := relayTestHistory()

	window := relayHistoryWindowKeepUserText(history, "C", 3)

	assertRelayWindow(t, window, []string{
		"u:问题一",
		"u:问题二",
		"u:问题三",
		"u:问题四", "C:丙四",
	})
}

// TestKeepUserTextWindow_DoesNotMutateInput：窗口是新切片，不能改动传入的 history
// （在途的其它成员提示词还在用它）。
func TestKeepUserTextWindow_DoesNotMutateInput(t *testing.T) {
	history := relayTestHistory()
	before := strings.Join(relayWindowDigest(history), "|")

	_ = relayHistoryWindowKeepUserText(history, "A", 3)

	after := strings.Join(relayWindowDigest(history), "|")
	if before != after {
		t.Fatalf("输入 history 被改动：before=%s after=%s", before, after)
	}
}

// TestRelayHistoryBlock_OldUserTextInPrompt：端到端钉住——buildPrompt 里能拿到
// 锚点之前那条用户消息（「问题一」），这正是用户反馈「没读到历史记忆」的那类话。
func TestRelayHistoryBlock_OldUserTextInPrompt(t *testing.T) {
	history := relayTestHistory()

	block := relayHistoryBlock(history, 2000, "A", 3)

	if !strings.Contains(block, "问题一") {
		t.Fatalf("上下文段里缺少锚点之前的用户消息「问题一」：%s", block)
	}
	// agent 回复仍按锚点裁：「甲一」在 A 的锚点之前，不该出现。
	if strings.Contains(block, "甲一") {
		t.Fatalf("上下文段里出现了锚点之前的 agent 回复「甲一」：%s", block)
	}
}
