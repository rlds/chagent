// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
	agenttools "github.com/rlds/chagent/pkg/tools"
)

// registerPersistedActiveTurn 模拟回合进行中：把当前回合已持久化的消息挂到
// AgentLoop 的活动回合状态上，使强压能通过 persistedMessages 保护当前回合尾部。
func registerPersistedActiveTurn(
	t *testing.T,
	al *AgentLoop,
	sessionKey string,
	history []providers.Message,
) *turnState {
	t.Helper()
	ts := &turnState{sessionKey: sessionKey}
	for _, msg := range history {
		ts.recordPersistedMessage(msg)
	}
	al.registerActiveTurn(ts)
	t.Cleanup(func() { al.clearActiveTurn(ts) })
	return ts
}

// TestForceCompressionProtectsActiveTurnTail 覆盖 T-MEM-05 强压修正：
// 单回合且活动回合尾部已持久化时，强压必须保留当前用户消息与当前回合工具结果，
// 只能进一步裁剪工具结果，绝不能退化为“只剩首条 user”。
func TestForceCompressionProtectsActiveTurnTail(t *testing.T) {
	// 窗口 1800 / 预留 100：标准裁剪后的工具结果（约 2k token）仍超限，
	// 但深度裁剪（300+100 runes）足以回到窗口内，因此不需要丢弃任何消息。
	_, agent, lcm := newCompressionTestLoop(t, 1800, 100, &simpleMockProvider{response: "x"})

	const sessionKey = "mem05-active-turn"
	toolPayload := strings.Repeat("T", 12_000)
	history := []providers.Message{
		msgUser("当前回合问题"),
		msgAssistantTC("tc-cur"),
		msgTool("tc-cur", toolPayload),
		msgAssistant("当前回合完成"),
	}
	agent.Sessions.SetHistory(sessionKey, history)
	registerPersistedActiveTurn(t, lcm.al, sessionKey, history)

	result, ok := lcm.forceCompression(sessionKey)
	if !ok {
		t.Fatal("forceCompression() = false, want true")
	}
	if result.DroppedMessages != 0 {
		t.Errorf("DroppedMessages = %d, want 0 (当前回合受保护, 不得丢弃消息)", result.DroppedMessages)
	}
	if result.ProtectedMessages != len(history) {
		t.Errorf("ProtectedMessages = %d, want %d", result.ProtectedMessages, len(history))
	}

	kept := agent.Sessions.GetHistory(sessionKey)
	if len(kept) != len(history) {
		t.Fatalf("kept history len = %d, want %d (不得丢弃当前回合消息)", len(kept), len(history))
	}
	if kept[0].Role != "user" || kept[0].Content != "当前回合问题" {
		t.Fatalf("kept[0] = %+v, want 当前回合用户消息", kept[0])
	}
	if kept[2].Role != "tool" || kept[2].ToolCallID != "tc-cur" {
		t.Fatalf("kept[2] = %+v, want 当前回合工具结果", kept[2])
	}
	if !strings.Contains(kept[2].Content, "工具输出中段已裁剪") {
		t.Fatalf("工具结果未被裁剪: %q", truncateSummaryText(kept[2].Content, 80))
	}
	if got, want := len([]rune(kept[2].Content)), len([]rune(toolPayload)); got >= want {
		t.Errorf("深度裁剪后工具结果 rune len = %d, want < %d", got, want)
	}

	// spill 定位符必须指向包含完整原始输出的可读文件。
	spillPath := spilledPathFromContent(t, kept[2].Content)
	stored, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("ReadFile(spill %q) error = %v", spillPath, err)
	}
	if string(stored) != toolPayload {
		t.Errorf("spill 内容 len = %d, want 原始工具输出 len %d", len(stored), len(toolPayload))
	}

	summary := agent.Sessions.GetSummary(sessionKey)
	for _, want := range []string{"【紧急压缩】", "【压缩摘要】", "保护：当前回合", "工具输出"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary 缺少结构化内容 %q，got:\n%s", want, summary)
		}
	}
}

// TestForceCompressionSingleTurnFallbackKeepsUserAndToolResult 覆盖无活动回合时的
// 单回合兜底：深度裁剪仍超限时，必须保留当前用户消息 + 最近的完整工具组，
// 而不是旧实现的“只剩首条 user”。
func TestForceCompressionSingleTurnFallbackKeepsUserAndToolResult(t *testing.T) {
	// 8 个工具组的深度裁剪结果（约 1.4k token）仍超窗口；只能丢弃中段工具组。
	_, agent, lcm := newCompressionTestLoop(t, 1200, 100, &simpleMockProvider{response: "x"})

	const sessionKey = "mem05-single-turn"
	const groupCount = 8
	history := []providers.Message{msgUser("单回合任务")}
	for i := 1; i <= groupCount; i++ {
		id := fmt.Sprintf("tc%d", i)
		history = append(history,
			msgAssistantTC(id),
			msgTool(id, strings.Repeat("G", 12_000)),
		)
	}
	history = append(history, msgAssistant("全部完成"))
	agent.Sessions.SetHistory(sessionKey, history)

	result, ok := lcm.forceCompression(sessionKey)
	if !ok {
		t.Fatal("forceCompression() = false, want true")
	}
	if result.DroppedMessages == 0 {
		t.Fatal("DroppedMessages = 0, want > 0 (单回合中段应被丢弃)")
	}
	if result.StillOverBudget {
		t.Fatalf("StillOverBudget = true, want false (保底视图应回到窗口内): %v", result.Err)
	}

	kept := agent.Sessions.GetHistory(sessionKey)
	if len(kept) != 4 {
		t.Fatalf("kept len = %d, want 4 (user + 最近工具组 + 最终答复): %+v", len(kept), kept)
	}
	if kept[0].Role != "user" || kept[0].Content != "单回合任务" {
		t.Fatalf("kept[0] = %+v, want 当前用户消息", kept[0])
	}
	if kept[1].Role != "assistant" || len(kept[1].ToolCalls) != 1 || kept[1].ToolCalls[0].ID != "tc8" {
		t.Fatalf("kept[1] = %+v, want 最近工具调用 tc8", kept[1])
	}
	if kept[2].Role != "tool" || kept[2].ToolCallID != "tc8" {
		t.Fatalf("kept[2] = %+v, want 最近工具结果 tc8", kept[2])
	}
	if !strings.Contains(kept[2].Content, "工具输出中段已裁剪") {
		t.Error("最近工具结果应保留裁剪后的头尾与定位符")
	}

	summary := agent.Sessions.GetSummary(sessionKey)
	for _, want := range []string{"【紧急压缩】", "【压缩摘要】", "关键内容（已丢弃部分）"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary 缺少结构化内容 %q，got:\n%s", want, summary)
		}
	}
	if !strings.Contains(summary, fmt.Sprintf("%d 条消息", result.DroppedMessages)) {
		t.Errorf("summary 应包含结构化丢弃条数 %d，got:\n%s", result.DroppedMessages, summary)
	}
}

// TestForceCompressionMultiTurnKeepsCurrentTurnTail 覆盖多回合且无活动回合保护的场景：
// 旧回合按完整回合丢弃后，最后一个回合本身仍超限时，必须在该回合内部保底压缩，
// 保留其用户消息与最近工具组，绝不把历史丢空。
func TestForceCompressionMultiTurnKeepsCurrentTurnTail(t *testing.T) {
	_, agent, lcm := newCompressionTestLoop(t, 1200, 100, &simpleMockProvider{response: "x"})

	const sessionKey = "mem05-multi-turn"
	const groupCount = 8
	history := []providers.Message{
		msgUser("旧问题"),
		msgAssistant("旧回答"),
		msgUser("当前问题"),
	}
	for i := 1; i <= groupCount; i++ {
		id := fmt.Sprintf("tc%d", i)
		history = append(history,
			msgAssistantTC(id),
			msgTool(id, strings.Repeat("G", 12_000)),
		)
	}
	history = append(history, msgAssistant("完成"))
	agent.Sessions.SetHistory(sessionKey, history)

	result, ok := lcm.forceCompression(sessionKey)
	if !ok {
		t.Fatal("forceCompression() = false, want true")
	}
	kept := agent.Sessions.GetHistory(sessionKey)
	if len(kept) == 0 {
		t.Fatal("强压把历史丢空了")
	}
	if kept[0].Role != "user" || kept[0].Content != "当前问题" {
		t.Fatalf("kept[0] = %+v, want 当前回合用户消息", kept[0])
	}
	if len(kept) < 3 || kept[1].Role != "assistant" || kept[2].Role != "tool" {
		t.Fatalf("kept = %+v, want 当前用户消息 + 完整工具组", kept)
	}
	if result.DroppedMessages == 0 {
		t.Fatalf("DroppedMessages = 0, want > 0 (旧回合与中段工具组应被丢弃)")
	}
	summary := agent.Sessions.GetSummary(sessionKey)
	if !strings.Contains(summary, "【压缩摘要】") || !strings.Contains(summary, "关键内容（已丢弃部分）") {
		t.Errorf("summary 缺少结构化内容，got:\n%s", summary)
	}
}

// budgetBigTool 返回超大工具结果，用于驱动请求预算裁剪。
type budgetBigTool struct {
	payload string
}

func (m *budgetBigTool) Name() string        { return "budget_big_tool" }
func (m *budgetBigTool) Description() string { return "Returns a large payload for budget tests" }
func (m *budgetBigTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}
}
func (m *budgetBigTool) Execute(context.Context, map[string]any) *agenttools.ToolResult {
	return agenttools.SilentResult(m.payload)
}

// budgetScriptProvider 第一次调用请求工具，之后返回最终答案，并记录每次真实请求。
type budgetScriptProvider struct {
	mu       sync.Mutex
	requests []budgetRecordedRequest
}

type budgetRecordedRequest struct {
	messages []providers.Message
	tools    []providers.ToolDefinition
}

func (m *budgetScriptProvider) Chat(
	_ context.Context,
	messages []providers.Message,
	tools []providers.ToolDefinition,
	_ string,
	_ map[string]any,
) (*providers.LLMResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, budgetRecordedRequest{
		messages: append([]providers.Message(nil), messages...),
		tools:    append([]providers.ToolDefinition(nil), tools...),
	})
	call := len(m.requests)
	m.mu.Unlock()
	if call == 1 {
		return &providers.LLMResponse{
			Content: "调用工具",
			ToolCalls: []providers.ToolCall{{
				ID:        "call_budget_big",
				Type:      "function",
				Name:      "budget_big_tool",
				Arguments: map[string]any{},
			}},
		}, nil
	}
	return &providers.LLMResponse{Content: "完成", ToolCalls: []providers.ToolCall{}}, nil
}

func (m *budgetScriptProvider) GetDefaultModel() string { return "budget-script-model" }

func (m *budgetScriptProvider) recordedRequests() []budgetRecordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]budgetRecordedRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

// budgetPayload 构造一个有空格/换行的超大文本载荷：它不会命中“看起来像 base64”
// 的工具结果清洗规则，因此能真实进入请求预算与裁剪路径。
func budgetPayload() string {
	var b strings.Builder
	for i := 0; b.Len() < 40_000; i++ {
		fmt.Fprintf(&b, "line %04d: the quick brown fox jumps over the lazy dog\n", i)
	}
	return b.String()
}

// newBudgetTestLoop 构建带显式窗口/输出预留与超大工具的最小 AgentLoop。
func newBudgetTestLoop(
	t *testing.T,
	contextWindow, maxTokens int,
	provider providers.LLMProvider,
) (*AgentLoop, *budgetBigTool) {
	t.Helper()
	cfg := &config.Config{Agents: config.AgentsConfig{Defaults: config.AgentDefaults{
		Workspace:         t.TempDir(),
		ModelName:         "budget-model",
		MaxTokens:         maxTokens,
		MaxToolIterations: 4,
		ContextWindow:     contextWindow,
	}}}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	// 本用例验证“请求预算裁剪/强压”逻辑本身；关闭工具结果限长层的默认截断，
	// 否则超大工具结果会先被 T-TOOL-02 的 4k token 上限截断，预算路径不再触发。
	if defaultAgent := al.registry.GetDefaultAgent(); defaultAgent != nil {
		defaultAgent.Tools.SetResultLimits(agenttools.ResultLimits{MaxTokens: 1_000_000})
	}
	tool := &budgetBigTool{payload: budgetPayload()}
	al.RegisterTool(tool)
	return al, tool
}

// runBudgetTurn 驱动一个真实回合（SetupTurn → LLM → 工具 → LLM）。
func runBudgetTurn(t *testing.T, al *AgentLoop, sessionKey string) {
	t.Helper()
	agent := al.registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("expected default agent")
	}
	_, _, _, err := al.runAgentLoop(context.Background(), agent, processOptions{
		Dispatch:        DispatchRequest{SessionKey: sessionKey, UserMessage: "请运行工具"},
		DefaultResponse: defaultResponse,
		EnableSummary:   false,
		SendResponse:    false,
	})
	if err != nil {
		t.Fatalf("runAgentLoop() error = %v", err)
	}
}

// assertRequestsFitBudget 断言每一次真实 provider 请求都在窗口预算内。
func assertRequestsFitBudget(
	t *testing.T,
	window, maxTokens int,
	requests []budgetRecordedRequest,
) {
	t.Helper()
	if len(requests) < 2 {
		t.Fatalf("provider requests = %d, want >= 2 (tool call + final)", len(requests))
	}
	for i, req := range requests {
		if isOverContextBudget(window, req.messages, req.tools, maxTokens) {
			t.Errorf("request[%d] 超出预算：messages+toolDefs+maxTokens > %d（messages=%d, defs=%d）",
				i, window, estimateMessagesTokens(req.messages), EstimateToolDefsTokens(req.tools))
		}
	}
}

// findToolResultMessage 返回 requests 中第一条指定 toolCallID 的工具结果。
func findToolResultMessage(
	t *testing.T,
	requests []budgetRecordedRequest,
	toolCallID string,
) providers.Message {
	t.Helper()
	for _, req := range requests {
		for _, msg := range req.messages {
			if msg.Role == "tool" && msg.ToolCallID == toolCallID {
				return msg
			}
		}
	}
	t.Fatalf("未找到 toolCallID=%s 的工具结果", toolCallID)
	return providers.Message{}
}

// TestRequestBudgetPrunesMemoryViewOnly 覆盖 T-MEM-05 回合内主动预算：
// 大工具结果把下一次请求推超窗口时，应在调用 provider 前裁剪内存视图并保留 spill，
// 而会话持久化历史仍保存完整原始工具输出。
func TestRequestBudgetPrunesMemoryViewOnly(t *testing.T) {
	const window = 15_000
	const maxTokens = 4096
	provider := &budgetScriptProvider{}
	al, _ := newBudgetTestLoop(t, window, maxTokens, provider)

	const sessionKey = "mem05-request-budget"
	runBudgetTurn(t, al, sessionKey)

	requests := provider.recordedRequests()
	assertRequestsFitBudget(t, window, maxTokens, requests)

	toolMsg := findToolResultMessage(t, requests, "call_budget_big")
	if !strings.Contains(toolMsg.Content, "工具输出中段已裁剪") {
		t.Fatalf("请求中的工具结果未被裁剪: %q", truncateSummaryText(toolMsg.Content, 80))
	}

	// 只改内存视图：持久化历史保留工具结果限长层（T-TOOL-02）处理后的内容，
	// 但不得带有本请求预算裁剪的新标记。
	agent := al.registry.GetDefaultAgent()
	persisted := agent.Sessions.GetHistory(sessionKey)
	var persistedTool *providers.Message
	for i := range persisted {
		if persisted[i].Role == "tool" && persisted[i].ToolCallID == "call_budget_big" {
			persistedTool = &persisted[i]
		}
	}
	if persistedTool == nil {
		t.Fatal("持久化历史中缺少当前回合工具结果")
	}
	if strings.Contains(persistedTool.Content, "工具输出中段已裁剪") {
		t.Errorf("持久化历史被请求预算裁剪改写: %q", truncateSummaryText(persistedTool.Content, 80))
	}
	if !strings.Contains(persistedTool.Content, "line 0000") {
		t.Errorf("持久化工具结果丢失原始内容: %q", truncateSummaryText(persistedTool.Content, 80))
	}
	if got, want := len([]rune(toolMsg.Content)), len([]rune(persistedTool.Content)); got >= want {
		t.Errorf("请求内工具结果 rune len = %d, want < 持久化 len %d", got, want)
	}

	// spill 定位符可回读裁剪前的工具输出（限长层处理后的完整可见文本）。
	spillPath := spilledPathFromContent(t, toolMsg.Content)
	stored, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("ReadFile(spill %q) error = %v", spillPath, err)
	}
	if string(stored) != persistedTool.Content {
		t.Errorf("spill 内容 len = %d, want 裁剪前工具输出 len %d", len(stored), len(persistedTool.Content))
	}
}

// TestRequestBudgetEscalatesToStrongCompression 覆盖“裁剪后仍超预算继续走既有压缩逻辑”：
// 小窗口下强压必须考虑系统提示等固定开销，深度裁剪工具结果并保护当前回合，
// 使每一次请求都回到预算内。
// 2026-12-26：内核提示词补充 exec 结构化/密钥规范（约 +450 估算 token）后，
// 窗口由 11000 等比上调至 11500，保持“固定开销 + 工具结果”仍需强压的紧边界。
func TestRequestBudgetEscalatesToStrongCompression(t *testing.T) {
	const window = 11_500
	const maxTokens = 4096
	provider := &budgetScriptProvider{}
	al, _ := newBudgetTestLoop(t, window, maxTokens, provider)

	const sessionKey = "mem05-request-compress"
	runBudgetTurn(t, al, sessionKey)

	requests := provider.recordedRequests()
	assertRequestsFitBudget(t, window, maxTokens, requests)

	toolMsg := findToolResultMessage(t, requests, "call_budget_big")
	if !strings.Contains(toolMsg.Content, "工具输出中段已裁剪") {
		t.Fatalf("强压后请求中的工具结果未被裁剪: %q", truncateSummaryText(toolMsg.Content, 80))
	}

	// 当前回合的用户消息与工具结果必须仍在持久化历史中（不得被强压丢弃）。
	agent := al.registry.GetDefaultAgent()
	persisted := agent.Sessions.GetHistory(sessionKey)
	var hasUser, hasTool bool
	for _, msg := range persisted {
		if msg.Role == "user" && msg.Content == "请运行工具" {
			hasUser = true
		}
		if msg.Role == "tool" && msg.ToolCallID == "call_budget_big" {
			hasTool = true
			if !strings.Contains(msg.Content, "工具输出中段已裁剪") {
				t.Errorf("持久化工具结果应保留裁剪标记: %q", truncateSummaryText(msg.Content, 80))
			}
			spillPath := spilledPathFromContent(t, msg.Content)
			stored, err := os.ReadFile(spillPath)
			if err != nil {
				t.Fatalf("ReadFile(spill %q) error = %v", spillPath, err)
			}
			if !strings.Contains(string(stored), "line 0000") {
				t.Errorf("spill 丢失原始工具输出: %q", truncateSummaryText(string(stored), 80))
			}
			if len(stored) <= len([]rune(msg.Content)) {
				t.Errorf("spill 内容 len = %d, want > 裁剪后视图 len %d", len(stored), len([]rune(msg.Content)))
			}
		}
	}
	if !hasUser {
		t.Fatal("强压丢弃了当前回合用户消息")
	}
	if !hasTool {
		t.Fatal("强压丢弃了当前回合工具结果")
	}

	summary := agent.Sessions.GetSummary(sessionKey)
	if !strings.Contains(summary, "【紧急压缩】") || !strings.Contains(summary, "【压缩摘要】") {
		t.Errorf("强压摘要缺少结构化内容，got:\n%s", summary)
	}
}
