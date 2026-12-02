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

func TestBuildLLMRoleStreamPrompt(t *testing.T) {
	system, user := buildLLMRoleStreamPrompt(llmRoleStreamInput{
		Topic:                "ai 是否可以替代人类",
		Goal:                 "辩论",
		RecommendationPrompt: "为这个议题推荐角色，立场互斥。",
		BatchSize:            3,
		Index:                1,
		ExistingNames:        []string{"技术乐观派", "人文守夜人"},
	})
	if system == "" || user == "" {
		t.Fatalf("prompts must not be empty")
	}
	for _, want := range []string{"为这个议题推荐角色", "第 2 个", "共 3 个", "ai 是否可以替代人类", "技术乐观派", "人文守夜人", "role_prompt", "speaking_order"} {
		if !strings.Contains(system+user, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
}

func TestExtractJSONObject(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{`{"role_name":"x"}`, true},
		{"```json\n{\"role_name\":\"x\"}\n```", true},
		{"好的，这是结果：{\"role_name\":\"x\"} 请查收", true},
		{"no json here", false},
		{"[1,2,3]", false},
	}
	for _, c := range cases {
		got, ok := extractJSONObject(c.in)
		if ok != c.want {
			t.Fatalf("extract(%q) ok=%v want %v", c.in, ok, c.want)
		}
		if ok {
			var m map[string]interface{}
			if err := json.Unmarshal(got, &m); err != nil {
				t.Fatalf("extract(%q) produced invalid JSON: %v", c.in, err)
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

func TestLLMRecommendOneRole(t *testing.T) {
	logger := newStreamTestLogger()
	client := fakeLLMGateway(t, []string{
		"```json\n{\"role_name\":\"技术乐观派\",\"role_prompt\":\"你是技术乐观派，相信 AI 会放大人类能力。\",\"speaking_order\":9}\n```",
	})
	role, err := llmRecommendOneRole(context.Background(), client, llmRoleStreamInput{
		Topic: "t", BatchSize: 1, Index: 0,
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := role["role_name"]; got != "技术乐观派" {
		t.Fatalf("role_name = %v", got)
	}
	// speaking_order 采用服务端传入的 Index，不信任模型输出（模型回了 9）。
	if got := role["speaking_order"]; got != 0 {
		t.Fatalf("speaking_order = %v, want index 0", got)
	}
}

func TestLLMRecommendOneRoleRetryOnGarbage(t *testing.T) {
	logger := newStreamTestLogger()
	client := fakeLLMGateway(t, []string{
		"抱歉，我无法完成这个任务。",
		"{\"role_name\":\"质疑者\",\"role_prompt\":\"你是质疑者。\"}",
	})
	role, err := llmRecommendOneRole(context.Background(), client, llmRoleStreamInput{
		Topic: "t", BatchSize: 1, Index: 0,
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v (role=%v)", err, role)
	}
	if role["role_name"] != "质疑者" {
		t.Fatalf("role_name = %v", role["role_name"])
	}
}

func TestLLMRecommendOneRoleDuplicateNameRetries(t *testing.T) {
	logger := newStreamTestLogger()
	client := fakeLLMGateway(t, []string{
		"{\"role_name\":\"技术乐观派\",\"role_prompt\":\"你是技术乐观派。\"}",
		"{\"role_name\":\"执行派\",\"role_prompt\":\"你是执行派。\"}",
	})
	role, err := llmRecommendOneRole(context.Background(), client, llmRoleStreamInput{
		Topic: "t", BatchSize: 1, Index: 0, ExistingNames: []string{"技术乐观派"},
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if role["role_name"] != "执行派" {
		t.Fatalf("duplicate name should have been retried, got %v", role["role_name"])
	}
}

func TestLLMRecommendOneRoleTruncatesOverlongFields(t *testing.T) {
	logger := newStreamTestLogger()
	long := strings.Repeat("长", 600)
	client := fakeLLMGateway(t, []string{
		"{\"role_name\":\"" + strings.Repeat("名", 30) + "\",\"role_prompt\":\"" + long + "\"}",
	})
	role, err := llmRecommendOneRole(context.Background(), client, llmRoleStreamInput{
		Topic: "t", BatchSize: 1, Index: 0,
	}, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if runes(role["role_name"].(string)) > llmRoleNameMaxRunes {
		t.Fatalf("role_name not truncated")
	}
	if runes(role["role_prompt"].(string)) > llmRolePromptMaxRunes {
		t.Fatalf("role_prompt not truncated")
	}
}

func TestLLMRecommendOneRoleNotConfigured(t *testing.T) {
	logger := newStreamTestLogger()
	// 未配置（无 key / 无 baseURL）→ 禁用客户端 → 返回错误，由调用方回退设备端。
	client := llm.New(llm.Config{})
	if _, err := llmRecommendOneRole(context.Background(), client, llmRoleStreamInput{
		Topic: "t", BatchSize: 1, Index: 0,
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
