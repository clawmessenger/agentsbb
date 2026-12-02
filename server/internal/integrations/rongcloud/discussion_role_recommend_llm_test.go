package rongcloud

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/pkg/llm"
)

func TestSetupRecommendViaLLMFlag(t *testing.T) {
	t.Setenv("CLAW_SETUP_RECOMMEND_VIA_LLM", "")
	if !setupRecommendViaLLM() {
		t.Fatalf("default (unset) should be enabled")
	}
	for _, off := range []string{"0", "false", "OFF"} {
		t.Setenv("CLAW_SETUP_RECOMMEND_VIA_LLM", off)
		if setupRecommendViaLLM() {
			t.Fatalf("env=%q should disable", off)
		}
	}
	t.Setenv("CLAW_SETUP_RECOMMEND_VIA_LLM", "1")
	if !setupRecommendViaLLM() {
		t.Fatalf("env=1 should enable")
	}
}

func TestBuildLLMRoleBatchPrompt(t *testing.T) {
	system, user := buildLLMRoleBatchPrompt(llmRoleBatchInput{
		Topic:                "ai 是否可以替代人类",
		Goal:                 "辩论",
		RecommendationPrompt: "为这个议题推荐角色，立场互斥。",
		BatchSize:            5,
		ExistingNames:        []string{"技术乐观派", "人文守夜人"},
	})
	if system == "" || user == "" {
		t.Fatalf("prompts must not be empty")
	}
	for _, want := range []string{"为这个议题推荐角色", "5 个", "ai 是否可以替代人类", "技术乐观派", "人文守夜人", "role_prompt", "JSON 数组"} {
		if !strings.Contains(system+user, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
}

func TestExtractJSONArray(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{`[{"role_name":"x"}]`, true},
		{"```json\n[{\"role_name\":\"x\"}]\n```", true},
		{"好的，这是结果：[{\"role_name\":\"x\"}] 请查收", true},
		{"no json here", false},
		{`{"a":1}`, false},
	}
	for _, c := range cases {
		got, ok := extractJSONArray(c.in)
		if ok != c.want {
			t.Fatalf("extract(%q) ok=%v want %v", c.in, ok, c.want)
		}
		if ok {
			var s []map[string]interface{}
			if err := json.Unmarshal(got, &s); err != nil {
				t.Fatalf("extract(%q) produced invalid JSON array: %v", c.in, err)
			}
		}
	}
}

// fakeLLMGateway 返回一个 OpenAI 兼容的 /chat/completions 假网关，content 按调用
// 顺序从 responses 里取（耗尽后重复最后一条）。
func fakeLLMGateway(t *testing.T, responses []string) *llm.Client {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := responses[min(calls, len(responses)-1)]
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"choices": []map[string]interface{}{
				{"message": map[string]interface{}{"content": content}},
			},
		})
	}))
	t.Cleanup(srv.Close)
	client := llm.New(llm.Config{APIKey: "test", BaseURL: srv.URL, DefaultModel: "test-model"})
	if !client.Enabled() {
		t.Fatalf("fake client should be enabled")
	}
	return client
}

func batchJSON(names ...string) string {
	var b strings.Builder
	b.WriteString("[")
	for i, n := range names {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"role_name":"` + n + `","role_prompt":"你是` + n + `。"}`)
	}
	b.WriteString("]")
	return b.String()
}

func TestLLMRecommendRoleBatch(t *testing.T) {
	logger := newStreamTestLogger()
	client := fakeLLMGateway(t, []string{
		"```json\n" + batchJSON("技术乐观派", "人文守夜人", "质疑者", "执行派", "总结者") + "\n```",
	})
	roles, err := llmRecommendRoleBatch(context.Background(), client, llmRoleBatchInput{
		Topic: "t", BatchSize: 5,
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(roles) != 5 {
		t.Fatalf("roles = %d, want 5", len(roles))
	}
	// speaking_order 由服务端按数组顺序回填，不信任模型输出。
	for i, r := range roles {
		if r["speaking_order"] != i {
			t.Fatalf("role %d speaking_order = %v", i, r["speaking_order"])
		}
	}
	if roles[0]["role_name"] != "技术乐观派" {
		t.Fatalf("role_name = %v", roles[0]["role_name"])
	}
}

func TestLLMRecommendRoleBatchRetryOnGarbage(t *testing.T) {
	logger := newStreamTestLogger()
	client := fakeLLMGateway(t, []string{
		"抱歉，我无法完成这个任务。",
		batchJSON("质疑者", "执行派", "总结者"),
	})
	roles, err := llmRecommendRoleBatch(context.Background(), client, llmRoleBatchInput{
		Topic: "t", BatchSize: 5,
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(roles) != 3 || roles[0]["role_name"] != "质疑者" {
		t.Fatalf("retry should have produced 3 roles, got %v", roles)
	}
}

func TestLLMRecommendRoleBatchDropsDupAndBroken(t *testing.T) {
	logger := newStreamTestLogger()
	// 第 2 个角色与第 1 个撞名、第 4 个残缺：都应丢弃，剩下 3 个仍达标。
	client := fakeLLMGateway(t, []string{
		`[{"role_name":"技术乐观派","role_prompt":"你是技术乐观派。"},{"role_name":"技术乐观派","role_prompt":"重复"},{"role_name":"执行派","role_prompt":"你是执行派。"},{"role_name":"","role_prompt":""},{"role_name":"总结者","role_prompt":"你是总结者。"}]`,
	})
	roles, err := llmRecommendRoleBatch(context.Background(), client, llmRoleBatchInput{
		Topic: "t", BatchSize: 5,
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(roles) != 3 {
		t.Fatalf("valid roles = %d, want 3", len(roles))
	}
}

func TestLLMRecommendRoleBatchTooFewFails(t *testing.T) {
	logger := newStreamTestLogger()
	// 两次都只回 2 个有效角色（< llmRoleBatchMinRoles=3）→ 整批失败 → 设备端兜底。
	client := fakeLLMGateway(t, []string{
		batchJSON("甲", "乙"),
		batchJSON("丙", "丁"),
	})
	if _, err := llmRecommendRoleBatch(context.Background(), client, llmRoleBatchInput{
		Topic: "t", BatchSize: 5,
	}, logger); err == nil {
		t.Fatalf("batch under min roles should fail (fallback to device path)")
	}
}

func TestLLMRecommendRoleBatchTruncatesOverlongFields(t *testing.T) {
	logger := newStreamTestLogger()
	long := strings.Repeat("长", 600)
	client := fakeLLMGateway(t, []string{
		`[{"role_name":"` + strings.Repeat("名", 30) + `","role_prompt":"` + long + `"},{"role_name":"乙","role_prompt":"x"},{"role_name":"丙","role_prompt":"y"}]`,
	})
	roles, err := llmRecommendRoleBatch(context.Background(), client, llmRoleBatchInput{
		Topic: "t", BatchSize: 5,
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if runes(roles[0]["role_name"].(string)) > llmRoleNameMaxRunes {
		t.Fatalf("role_name not truncated")
	}
	if runes(roles[0]["role_prompt"].(string)) > llmRolePromptMaxRunes {
		t.Fatalf("role_prompt not truncated")
	}
}

func TestLLMRecommendRoleBatchNotConfigured(t *testing.T) {
	logger := newStreamTestLogger()
	// 未配置（无 key / 无 baseURL）→ 禁用客户端 → 返回错误，由调用方回退设备端。
	client := llm.New(llm.Config{})
	if _, err := llmRecommendRoleBatch(context.Background(), client, llmRoleBatchInput{
		Topic: "t", BatchSize: 5,
	}, logger); err == nil {
		t.Fatalf("disabled client should error (fallback to device path)")
	}
}

func TestNewLLMRoleID(t *testing.T) {
	id := newLLMRoleID()
	if !strings.HasPrefix(id, "role_") || len(id) <= len("role_") {
		t.Fatalf("role id = %q", id)
	}
	if newLLMRoleID() == id {
		t.Fatalf("role ids should be unique")
	}
}

func newStreamTestLogger() *slog.Logger { return slog.Default() }
