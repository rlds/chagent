package integrationtools

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func askTestContext(channel, chatID string) context.Context {
	ctx := WithToolInboundContext(context.Background(), channel, chatID, "msg-1", "")
	return WithToolSessionContext(ctx, "main", "session-1", nil)
}

func newTestAskTool(t *testing.T) (*AskUserQuestionTool, *atomic.Int32) {
	t.Helper()
	tool := NewAskUserQuestionTool(AskUserQuestionOptions{})
	var calls atomic.Int32
	tool.SetAskFunc(func(_ context.Context, _ AskRequest) AskResult {
		calls.Add(1)
		return AskResult{Status: AskStatusAnswered, Answer: "ok"}
	})
	return tool, &calls
}

func TestAskUserQuestionToolMetadata(t *testing.T) {
	tool := NewAskUserQuestionTool(AskUserQuestionOptions{})
	if got := tool.Name(); got != AskUserQuestionToolName {
		t.Fatalf("Name() = %q, want %q", got, AskUserQuestionToolName)
	}
	if got := tool.Description(); !strings.Contains(got, "提问") {
		t.Fatalf("Description() = %q, want Chinese description mentioning 提问", got)
	}
	if tool.ConcurrencySafe() {
		t.Fatal("ask_user_question must not be concurrency-safe (blocking/独占)")
	}

	params := tool.Parameters()
	if got := params["type"]; got != "object" {
		t.Fatalf("schema type = %v, want object", got)
	}
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema properties = %T, want map[string]any", params["properties"])
	}
	for _, name := range []string{"question", "options", "allow_free_text", "timeout_seconds"} {
		if _, exists := props[name]; !exists {
			t.Fatalf("schema missing property %q", name)
		}
	}
	required, ok := params["required"].([]string)
	if !ok || len(required) != 1 || required[0] != "question" {
		t.Fatalf("schema required = %v, want [question]", params["required"])
	}
}

func TestAskUserQuestionToolRequiresValidTarget(t *testing.T) {
	tool, calls := newTestAskTool(t)

	cases := []struct {
		name    string
		channel string
		chatID  string
	}{
		{name: "missing channel", channel: "", chatID: "chat-1"},
		{name: "missing chat id", channel: "pico", chatID: ""},
		{name: "internal channel", channel: "system", chatID: "chat-1"},
		{name: "internal cli channel", channel: "cli", chatID: "chat-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithToolInboundContext(context.Background(), tc.channel, tc.chatID, "", "")
			start := time.Now()
			result := tool.Execute(ctx, map[string]any{"question": "继续吗？"})
			if !result.IsError {
				t.Fatalf("Execute() = %+v, want error result", result)
			}
			if !strings.Contains(result.ForLLM, "交互目标") {
				t.Fatalf("ForLLM = %q, want 交互目标 hint", result.ForLLM)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("invalid target must not block, took %v", elapsed)
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("AskFunc called %d times for invalid targets, want 0", got)
	}
}

func TestAskUserQuestionToolValidation(t *testing.T) {
	tool := NewAskUserQuestionTool(AskUserQuestionOptions{MaxOptions: 3})
	ctx := askTestContext("pico", "chat-1")

	longQuestion := strings.Repeat("问", AskUserQuestionMaxQuestionRunes+1)
	cases := []struct {
		name string
		args map[string]any
	}{
		{name: "missing question", args: map[string]any{}},
		{name: "blank question", args: map[string]any{"question": "   "}},
		{name: "question too long", args: map[string]any{"question": longQuestion}},
		{name: "one option", args: map[string]any{"question": "q", "options": []any{"a"}}},
		{name: "too many options", args: map[string]any{
			"question": "q",
			"options":  []any{"a", "b", "c", "d"},
		}},
		{name: "invalid options type", args: map[string]any{"question": "q", "options": "a,b"}},
		{name: "invalid allow_free_text", args: map[string]any{"question": "q", "allow_free_text": 1}},
		{name: "invalid timeout type", args: map[string]any{"question": "q", "timeout_seconds": "later"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := tool.Execute(ctx, tc.args)
			if !result.IsError {
				t.Fatalf("Execute(%v) = %+v, want error result", tc.args, result)
			}
		})
	}
}

func TestAskUserQuestionToolPassesRequestAndMapsStatuses(t *testing.T) {
	cases := []struct {
		name       string
		result     AskResult
		wantError  bool
		wantSubstr string
	}{
		{
			name:       "answered free text",
			result:     AskResult{Status: AskStatusAnswered, Answer: "继续"},
			wantSubstr: "用户回答：继续",
		},
		{
			name:       "answered option index",
			result:     AskResult{Status: AskStatusAnswered, Answer: "2", OptionIndex: 2},
			wantSubstr: "用户回答：2（选项 2）",
		},
		{
			name:       "timeout",
			result:     AskResult{Status: AskStatusTimeout},
			wantSubstr: "超时",
		},
		{
			name:       "canceled",
			result:     AskResult{Status: AskStatusCanceled},
			wantSubstr: "取消",
		},
		{
			name:       "error",
			result:     AskResult{Status: AskStatusError, Message: "已有未回答的提问"},
			wantError:  true,
			wantSubstr: "已有未回答的提问",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := NewAskUserQuestionTool(AskUserQuestionOptions{DefaultTimeoutSeconds: 120})
			var got AskRequest
			tool.SetAskFunc(func(_ context.Context, req AskRequest) AskResult {
				got = req
				return tc.result
			})

			ctx := askTestContext("pico", "chat-1")
			result := tool.Execute(ctx, map[string]any{
				"question":        "选择方案？",
				"options":         []any{"方案A", "方案B"},
				"allow_free_text": false,
				"timeout_seconds": float64(33),
			})
			if result.IsError != tc.wantError {
				t.Fatalf("IsError = %v, want %v (result=%+v)", result.IsError, tc.wantError, result)
			}
			if !strings.Contains(result.ForLLM, tc.wantSubstr) {
				t.Fatalf("ForLLM = %q, want substring %q", result.ForLLM, tc.wantSubstr)
			}

			if got.Channel != "pico" || got.ChatID != "chat-1" {
				t.Fatalf("request target = %s/%s, want pico/chat-1", got.Channel, got.ChatID)
			}
			if got.AgentID != "main" || got.SessionKey != "session-1" {
				t.Fatalf("request session = %s/%s, want main/session-1", got.AgentID, got.SessionKey)
			}
			if got.Question != "选择方案？" {
				t.Fatalf("request question = %q", got.Question)
			}
			if len(got.Options) != 2 || got.Options[0] != "方案A" {
				t.Fatalf("request options = %v", got.Options)
			}
			if got.AllowFreeText {
				t.Fatal("request AllowFreeText = true, want false")
			}
			if got.Timeout != 33*time.Second {
				t.Fatalf("request timeout = %v, want 33s", got.Timeout)
			}
		})
	}
}

func TestAskUserQuestionToolDefaultsAndCaps(t *testing.T) {
	t.Run("uses configured default timeout", func(t *testing.T) {
		tool := NewAskUserQuestionTool(AskUserQuestionOptions{DefaultTimeoutSeconds: 120})
		var gotDuration time.Duration
		tool.SetAskFunc(func(_ context.Context, req AskRequest) AskResult {
			gotDuration = req.Timeout
			return AskResult{Status: AskStatusTimeout}
		})
		tool.Execute(askTestContext("pico", "chat-1"), map[string]any{"question": "q"})
		if gotDuration != 120*time.Second {
			t.Fatalf("timeout = %v, want 120s", gotDuration)
		}
	})

	t.Run("caps timeout at 1800", func(t *testing.T) {
		tool := NewAskUserQuestionTool(AskUserQuestionOptions{})
		var gotDuration time.Duration
		tool.SetAskFunc(func(_ context.Context, req AskRequest) AskResult {
			gotDuration = req.Timeout
			return AskResult{Status: AskStatusTimeout}
		})
		tool.Execute(askTestContext("pico", "chat-1"), map[string]any{
			"question":        "q",
			"timeout_seconds": float64(99999),
		})
		if gotDuration != AskUserQuestionMaxTimeoutSeconds*time.Second {
			t.Fatalf("timeout = %v, want %ds", gotDuration, AskUserQuestionMaxTimeoutSeconds)
		}
	})

	t.Run("zero max options falls back to 6", func(t *testing.T) {
		tool := NewAskUserQuestionTool(AskUserQuestionOptions{MaxOptions: 0})
		var callCount atomic.Int32
		tool.SetAskFunc(func(_ context.Context, _ AskRequest) AskResult {
			callCount.Add(1)
			return AskResult{Status: AskStatusTimeout}
		})
		result := tool.Execute(askTestContext("pico", "chat-1"), map[string]any{
			"question": "q",
			"options":  []any{"1", "2", "3", "4", "5", "6"},
		})
		if result.IsError {
			t.Fatalf("6 options rejected with default max: %+v", result)
		}
		if callCount.Load() != 1 {
			t.Fatal("expected AskFunc to be called for 6 valid options")
		}
	})
}

func TestAskUserQuestionToolWithoutAskFunc(t *testing.T) {
	tool := NewAskUserQuestionTool(AskUserQuestionOptions{})
	result := tool.Execute(askTestContext("pico", "chat-1"), map[string]any{"question": "q"})
	if !result.IsError || !strings.Contains(result.ForLLM, "未配置") {
		t.Fatalf("Execute() = %+v, want 未配置 error", result)
	}
}

func TestFormatAskUserQuestionContent(t *testing.T) {
	content := FormatAskUserQuestionContent("选择哪个？", []string{"A", "B"}, true)
	for _, want := range []string{"选择哪个？", "1. A", "2. B", "请回复选项编号", "/stop"} {
		if !strings.Contains(content, want) {
			t.Fatalf("content = %q, missing %q", content, want)
		}
	}

	strict := FormatAskUserQuestionContent("选择哪个？", []string{"A", "B"}, false)
	if strings.Contains(strict, "自由") {
		t.Fatalf("strict content must not offer free text: %q", strict)
	}

	free := FormatAskUserQuestionContent("你的想法？", nil, true)
	if !strings.Contains(free, "请直接输入回答") {
		t.Fatalf("free text content = %q, want 直接输入回答", free)
	}
}

func TestMatchAskOption(t *testing.T) {
	options := []string{"方案A", "方案B"}
	cases := []struct {
		answer string
		want   int
		ok     bool
	}{
		{answer: "1", want: 1, ok: true},
		{answer: " 2 ", want: 2, ok: true},
		{answer: "方案b", want: 2, ok: true},
		{answer: "方案C", want: 0, ok: false},
		{answer: "", want: 0, ok: false},
	}
	for _, tc := range cases {
		got, ok := MatchAskOption(tc.answer, options)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("MatchAskOption(%q) = (%d,%v), want (%d,%v)", tc.answer, got, ok, tc.want, tc.ok)
		}
	}
}
