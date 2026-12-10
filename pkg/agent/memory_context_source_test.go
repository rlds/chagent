// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// T-MEM-04 回归测试：记忆索引+今日日记作为持久上下文消息发布、
// 摘要去重、清空退役、历史收敛（supersede）。

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/providers/protocoltypes"
)

func memoryContextMessages(messages []providers.Message) []providers.Message {
	var out []providers.Message
	for _, msg := range messages {
		if msg.Context != nil && msg.Context.Kind == protocoltypes.ContextKindMemory {
			out = append(out, msg)
		}
	}
	return out
}

// 记忆索引 + 今日日记发布为持久上下文消息；摘要不变时不重复发布；
// 日记变化后发布新消息（旧消息由 supersede 收敛）。
func TestMemoryContextSource_PersistsAndDedups(t *testing.T) {
	workspace := setupWorkspace(t, map[string]string{
		"AGENT.md":         "# Agent\nmemory context source test.",
		"memory/MEMORY.md": "# Memory\n用户偏好简洁回答。",
	})
	defer os.RemoveAll(workspace)

	ms := NewMemoryStore(workspace)
	writeFactFile(t, ms, ms.TopicsDir(), "context-fact.md", "Context Fact", "记忆上下文来源测试。\n")
	writeMemoryFile(t, ms.getTodayFile(), "# 今日\n\n完成上下文来源测试。\n")

	cb := NewContextBuilder(workspace)
	cb.memory = ms
	req := PromptBuildRequest{CurrentMessage: "你好"}

	first := memoryContextMessages(cb.CollectContextMessages(context.Background(), req))
	if len(first) != 1 {
		t.Fatalf("expected one memory context message, got %#v", first)
	}
	msg := first[0]
	if msg.Role != "user" {
		t.Fatalf("memory context Role = %q, want user", msg.Role)
	}
	if msg.Context == nil || msg.Context.Digest == "" {
		t.Fatalf("memory context meta/digest missing: %#v", msg.Context)
	}
	if msg.Context.Form != MemoryContextFormIndex {
		t.Fatalf("memory context Form = %q, want %q", msg.Context.Form, MemoryContextFormIndex)
	}
	if len(msg.Context.Changes) != 1 || msg.Context.Changes[0].Scope != MemoryContextChangeScope {
		t.Fatalf("memory context change scope = %#v", msg.Context.Changes)
	}
	for _, snippet := range []string{"# 记忆", "## 长期记忆索引", "用户偏好简洁回答", "完成上下文来源测试"} {
		if !strings.Contains(msg.Content, snippet) {
			t.Fatalf("memory context missing %q:\n%s", snippet, msg.Content)
		}
	}

	// 摘要不变：不重复发布。
	req.History = append([]providers.Message(nil), first...)
	if repeated := memoryContextMessages(cb.CollectContextMessages(context.Background(), req)); len(repeated) != 0 {
		t.Fatalf("unchanged memory must not be republished, got %#v", repeated)
	}

	// 今日日记追加后摘要变化：发布新消息（digest 不同）。
	if err := ms.AppendToday("追加：新的一条过程记录。"); err != nil {
		t.Fatal(err)
	}
	updated := memoryContextMessages(cb.CollectContextMessages(context.Background(), req))
	if len(updated) != 1 {
		t.Fatalf("changed memory should publish one new context message, got %#v", updated)
	}
	if updated[0].Context.Digest == msg.Context.Digest {
		t.Fatal("memory context digest must change after daily note update")
	}
	if !strings.Contains(updated[0].Content, "追加：新的一条过程记录") {
		t.Fatalf("updated memory context missing appended note:\n%s", updated[0].Content)
	}
}

// 记忆被清空时发布退役消息；退役后不再重复发布。
func TestMemoryContextSource_Removal(t *testing.T) {
	workspace := setupWorkspace(t, map[string]string{
		"memory/MEMORY.md": "# Memory\n用户偏好简洁回答。",
	})
	defer os.RemoveAll(workspace)

	ms := NewMemoryStore(workspace)
	cb := NewContextBuilder(workspace)
	cb.memory = ms
	req := PromptBuildRequest{CurrentMessage: "你好"}

	first := memoryContextMessages(cb.CollectContextMessages(context.Background(), req))
	if len(first) != 1 {
		t.Fatalf("expected initial memory context, got %#v", first)
	}

	if err := os.RemoveAll(ms.MemoryDir()); err != nil {
		t.Fatal(err)
	}
	req.History = append([]providers.Message(nil), first...)
	removed := memoryContextMessages(cb.CollectContextMessages(context.Background(), req))
	if len(removed) != 1 {
		t.Fatalf("expected removal notice after memory cleared, got %#v", removed)
	}
	if removed[0].Context.Form != MemoryContextFormRemoved {
		t.Fatalf("removal Form = %q, want %q", removed[0].Context.Form, MemoryContextFormRemoved)
	}
	if !strings.Contains(removed[0].Content, "记忆索引已清空") {
		t.Fatalf("removal content unexpected: %q", removed[0].Content)
	}

	req.History = append(req.History, removed...)
	if again := memoryContextMessages(cb.CollectContextMessages(context.Background(), req)); len(again) != 0 {
		t.Fatalf("removal must not repeat, got %#v", again)
	}
}

// 历史收敛：只保留最新一条记忆上下文消息，普通消息与技能目录不受影响。
func TestSupersedeContextMessages_KeepsLatestMemory(t *testing.T) {
	history := []providers.Message{
		{Role: "user", Content: "hi"},
		{Role: "user", Content: "old memory", Context: &protocoltypes.ContextMeta{
			Kind: protocoltypes.ContextKindMemory, Digest: "old",
		}},
		{Role: "assistant", Content: "ok"},
		{Role: "user", Content: "new memory", Context: &protocoltypes.ContextMeta{
			Kind: protocoltypes.ContextKindMemory, Digest: "new",
		}},
		{Role: "user", Content: "catalog", Context: &protocoltypes.ContextMeta{
			Kind: protocoltypes.ContextKindSkillCatalog, Digest: "c1",
		}},
	}
	out := supersedeContextMessages(history)
	var memories int
	var latest string
	for _, msg := range out {
		if msg.Context != nil && msg.Context.Kind == protocoltypes.ContextKindMemory {
			memories++
			latest = msg.Content
		}
	}
	if memories != 1 || latest != "new memory" {
		t.Fatalf("supersede kept %d memory messages (latest=%q), want 1 newest", memories, latest)
	}
	// 非记忆上下文与普通消息保持。
	if len(out) != 4 {
		t.Fatalf("supersede dropped unrelated messages: got %d, want 4 (%#v)", len(out), out)
	}
}

// 静态前缀不包含记忆；记忆通过持久上下文消息进入模型可见输入。
func TestMemoryContext_NotInStaticPrefixButVisibleInContextMessages(t *testing.T) {
	workspace := setupWorkspace(t, map[string]string{
		"memory/MEMORY.md": "# Memory\nSTATICPREFIXSENTINEL",
	})
	defer os.RemoveAll(workspace)

	cb := NewContextBuilder(workspace)
	if prompt := cb.BuildSystemPrompt(); strings.Contains(prompt, "STATICPREFIXSENTINEL") {
		t.Fatalf("static system prompt must not contain memory index:\n%s", prompt)
	}
	messages := memoryContextMessages(cb.CollectContextMessages(context.Background(), PromptBuildRequest{}))
	if len(messages) != 1 || !strings.Contains(messages[0].Content, "STATICPREFIXSENTINEL") {
		t.Fatalf("memory must be visible via durable context message, got %#v", messages)
	}
	// 记忆文件路径断言（避免 setupWorkspace 生成空目录误报）。
	if _, err := os.Stat(filepath.Join(workspace, "memory", "MEMORY.md")); err != nil {
		t.Fatalf("test fixture missing: %v", err)
	}
}

// 回合级集成：真实 runTurn 的首个 LLM 请求里，记忆以持久上下文消息出现，
// 静态 system prompt 不含记忆索引，且消息随会话持久化。
func TestMemoryContextInjectedAsDurableMessageInRealTurn(t *testing.T) {
	provider := &loopFixProvider{steps: []loopFixLLMStep{{content: "完成"}}}
	fixture := newLoopFixFixture(t, provider)

	const sentinel = "INTEGRATIONMEMORYSENTINEL"
	writeTestFile := func(rel, content string) {
		t.Helper()
		path := filepath.Join(fixture.workspace, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write memory fixture: %v", err)
		}
	}
	writeTestFile("memory/MEMORY.md", "# Memory\n"+sentinel+" 用户偏好简洁回答。\n")
	store := fixture.agent.ContextBuilder.memory
	daily := store.getTodayFile()
	if err := os.MkdirAll(filepath.Dir(daily), 0o755); err != nil {
		t.Fatalf("mkdir daily dir: %v", err)
	}
	if err := os.WriteFile(daily, []byte("# 今日\n\n回合级记忆注入测试。\n"), 0o600); err != nil {
		t.Fatalf("write daily note: %v", err)
	}

	const sessionKey = "session-memory-context"
	fixture.runTurn(t, sessionKey, "你好")

	provider.mu.Lock()
	if len(provider.calls) == 0 {
		provider.mu.Unlock()
		t.Fatal("provider received no requests")
	}
	first := append([]providers.Message(nil), provider.calls[0]...)
	provider.mu.Unlock()

	if len(first) == 0 || first[0].Role != "system" {
		t.Fatalf("first message should be system, got %#v", first)
	}
	if strings.Contains(first[0].Content, sentinel) {
		t.Fatalf("static system prompt must not contain memory index:\n%s", first[0].Content)
	}
	memoryMessages := memoryContextMessages(first)
	if len(memoryMessages) != 1 {
		t.Fatalf("expected one memory context message in first request, got %#v", memoryMessages)
	}
	if !strings.Contains(memoryMessages[0].Content, sentinel) {
		t.Fatalf("memory context message missing index content: %q", memoryMessages[0].Content)
	}

	history := fixture.agent.Sessions.GetHistory(sessionKey)
	if persisted := memoryContextMessages(history); len(persisted) == 0 {
		t.Fatalf("memory context message should be persisted in session history: %#v", history)
	}
}
