package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	runtimeevents "github.com/rlds/chagent/pkg/events"
	"github.com/rlds/chagent/pkg/providers"
	integrationtools "github.com/rlds/chagent/pkg/tools/integration"
)

func TestWithAskUserQuestionCompanion(t *testing.T) {
	if got := withAskUserQuestionCompanion(nil, true); got != nil {
		t.Fatalf("nil allowlist must stay nil (all tools allowed), got %v", got)
	}
	if got := withAskUserQuestionCompanion([]string{}, true); len(got) != 0 {
		t.Fatalf("explicit empty allowlist must stay empty, got %v", got)
	}
	if got := withAskUserQuestionCompanion([]string{"read_file"}, false); len(got) != 1 {
		t.Fatalf("disabled ask must not become companion, got %v", got)
	}
	got := withAskUserQuestionCompanion([]string{"read_file"}, true)
	if len(got) != 2 || got[1] != integrationtools.AskUserQuestionToolName {
		t.Fatalf("companion allowlist = %v, want [read_file ask_user_question]", got)
	}
	// 已在 allowlist 中时不重复追加。
	already := withAskUserQuestionCompanion([]string{"read_file", integrationtools.AskUserQuestionToolName}, true)
	if len(already) != 2 {
		t.Fatalf("duplicate companion allowlist = %v, want 2 entries", already)
	}
}

func TestAskUserQuestionAllowlistCompanionRegistration(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "AGENT.md"), []byte(`---
tools: [read_file]
---
# Agent
`), 0o600); err != nil {
		t.Fatalf("write AGENT.md: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = workspace
	cfg.Tools.AskUserQuestion.Enabled = true
	msgBus := bus.NewMessageBus()
	al := NewAgentLoop(cfg, msgBus, &askFlowProvider{askArgs: defaultAskArgs(), final: "done"})
	t.Cleanup(al.Close)

	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		t.Fatal("expected default agent")
	}
	// 显式 allowlist 会挡住未声明的工具；启用 ask 后它作为 companion 注册。
	if _, ok := agent.Tools.Get(integrationtools.AskUserQuestionToolName); !ok {
		t.Fatalf("ask_user_question must be registered as allowlist companion, registered=%v", agent.Tools.List())
	}
	// 未声明的非 companion 工具仍被 allowlist 挡住。
	if _, ok := agent.Tools.Get("write_file"); ok {
		t.Fatal("write_file must stay blocked by AGENT.md allowlist")
	}
}

// askFlowProvider 首轮返回 ask_user_question 工具调用，次轮返回最终答复。
// 它记录每轮收到的消息，用于断言答案作为工具结果回到模型、且没有把
// 用户回答重复写成新的用户消息。
type askFlowProvider struct {
	mu      sync.Mutex
	askArgs map[string]any
	final   string
	calls   int
	rounds  [][]providers.Message
}

func (p *askFlowProvider) Chat(
	_ context.Context,
	messages []providers.Message,
	_ []providers.ToolDefinition,
	_ string,
	_ map[string]any,
) (*providers.LLMResponse, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.rounds = append(p.rounds, append([]providers.Message(nil), messages...))
	p.mu.Unlock()

	if call == 1 {
		return &providers.LLMResponse{
			ToolCalls: []providers.ToolCall{{
				ID:        "call-ask-1",
				Type:      "function",
				Name:      integrationtools.AskUserQuestionToolName,
				Arguments: p.askArgs,
			}},
		}, nil
	}
	return &providers.LLMResponse{Content: p.final, ToolCalls: []providers.ToolCall{}}, nil
}

func (p *askFlowProvider) GetDefaultModel() string { return "ask-flow-model" }

func (p *askFlowProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *askFlowProvider) recordedRounds() [][]providers.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]providers.Message, len(p.rounds))
	for i, round := range p.rounds {
		out[i] = append([]providers.Message(nil), round...)
	}
	return out
}

// defaultAskArgs 返回带 5 秒超时的标准提问参数。
func defaultAskArgs() map[string]any {
	return map[string]any{
		"question":        "请选择继续方式？",
		"options":         []any{"继续", "停止"},
		"timeout_seconds": float64(5),
	}
}

func newAskTestLoop(t *testing.T, provider providers.LLMProvider, tweak func(*config.Config)) (*AgentLoop, *bus.MessageBus) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.MaxToolIterations = 6
	if tweak != nil {
		tweak(cfg)
	}
	msgBus := bus.NewMessageBus()
	al := NewAgentLoop(cfg, msgBus, provider)
	t.Cleanup(al.Close)
	return al, msgBus
}

// startAskRun 启动 AgentLoop.Run 并返回停止函数（停止后等待 Run 退出）。
func startAskRun(t *testing.T, al *AgentLoop) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- al.Run(ctx) }()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run() error = %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Error("timed out waiting for Run() to exit")
			}
		})
	}
}

func publishAskInbound(t *testing.T, msgBus *bus.MessageBus, channel, chatID, content string) {
	t.Helper()
	if err := msgBus.PublishInbound(context.Background(), bus.InboundMessage{
		Channel:  channel,
		ChatID:   chatID,
		SenderID: "user-1",
		Content:  content,
	}); err != nil {
		t.Fatalf("PublishInbound(%q) error = %v", content, err)
	}
}

func waitForAskOutbound(t *testing.T, msgBus *bus.MessageBus, substr string, timeout time.Duration) bus.OutboundMessage {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case outbound := <-msgBus.OutboundChan():
			if strings.Contains(outbound.Content, substr) {
				return outbound
			}
		case <-deadline:
			t.Fatalf("timed out waiting for outbound containing %q", substr)
			return bus.OutboundMessage{}
		}
	}
}

func waitForQuestionPending(t *testing.T, al *AgentLoop, key string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if broker := al.currentQuestionBroker(); broker != nil && broker.hasPending(key) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("question pending for %q did not appear within %v", key, timeout)
}

func findToolResultContaining(t *testing.T, provider *askFlowProvider, substr string) bool {
	t.Helper()
	for _, round := range provider.recordedRounds() {
		for _, msg := range round {
			if msg.Role == "tool" && strings.Contains(msg.Content, substr) {
				return true
			}
		}
	}
	return false
}

func TestAskUserQuestionDefaultDisabledNotRegistered(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "done"}
	al, _ := newAskTestLoop(t, provider, nil)

	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		t.Fatal("expected default agent")
	}
	if _, ok := agent.Tools.Get(integrationtools.AskUserQuestionToolName); ok {
		t.Fatal("ask_user_question must not be registered by default")
	}
	for _, def := range agent.Tools.ToProviderDefs() {
		if def.Function.Name == integrationtools.AskUserQuestionToolName {
			t.Fatal("ask_user_question must be invisible to the model by default")
		}
	}
	prompt := agent.ContextBuilder.BuildSystemPrompt()
	if strings.Contains(prompt, integrationtools.AskUserQuestionToolName) {
		t.Fatal("default system prompt must not reference ask_user_question")
	}
}

func TestAskUserQuestionEnabledRegistersTool(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "done"}
	al, _ := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
		cfg.Tools.AskUserQuestion.TimeoutSeconds = 42
		cfg.Tools.AskUserQuestion.MaxOptions = 4
	})

	agent := al.GetRegistry().GetDefaultAgent()
	tool, ok := agent.Tools.Get(integrationtools.AskUserQuestionToolName)
	if !ok {
		t.Fatal("ask_user_question must be registered when explicitly enabled")
	}
	askTool, ok := tool.(*integrationtools.AskUserQuestionTool)
	if !ok {
		t.Fatalf("registered tool = %T, want *integrationtools.AskUserQuestionTool", tool)
	}
	if askTool.ConcurrencySafe() {
		t.Fatal("ask_user_question must be exclusive")
	}
	found := false
	for _, def := range agent.Tools.ToProviderDefs() {
		if def.Function.Name == integrationtools.AskUserQuestionToolName {
			found = true
			if !strings.Contains(def.Function.Description, "提问") {
				t.Fatalf("tool description = %q, want Chinese 提问 guidance", def.Function.Description)
			}
		}
	}
	if !found {
		t.Fatal("ask_user_question missing from model tool definitions")
	}
}

func TestAskUserQuestionHumanTurnAnswered(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "已按回答继续"}
	al, msgBus := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	subscription, eventsCh, err := al.RuntimeEvents().
		KindPrefix("agent.question.").
		SubscribeChan(ctx, runtimeevents.SubscribeOptions{
			Name:         "ask-test",
			Buffer:       8,
			Backpressure: runtimeevents.DropNewest,
		})
	if err != nil {
		t.Fatalf("subscribe runtime events: %v", err)
	}
	defer subscription.Close()

	stop := startAskRun(t, al)

	publishAskInbound(t, msgBus, "pico", "chat-1", "开始任务")
	questionMsg := waitForAskOutbound(t, msgBus, "请选择继续方式？", 5*time.Second)
	if !strings.Contains(questionMsg.Content, "1. 继续") || !strings.Contains(questionMsg.Content, "2. 停止") {
		t.Fatalf("question content = %q, want numbered options", questionMsg.Content)
	}
	if questionMsg.SessionKey == "" {
		t.Fatal("question outbound must carry session_key")
	}

	// 用户回复编号即答案；该消息不得新起回合，也不得重复写历史。
	publishAskInbound(t, msgBus, "pico", "chat-1", "2")
	waitForAskOutbound(t, msgBus, "已按回答继续", 5*time.Second)

	if got := provider.callCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (answer must not start a new turn)", got)
	}
	if !findToolResultContaining(t, provider, "用户回答：2（选项 2）") {
		t.Fatalf("model did not receive tool result 用户回答：2（选项 2）; rounds=%v", provider.recordedRounds())
	}
	history := al.GetRegistry().GetDefaultAgent().Sessions.GetHistory(questionMsg.SessionKey)
	for _, msg := range history {
		if msg.Role == "user" && strings.TrimSpace(msg.Content) == "2" {
			t.Fatalf("answer must not be persisted as a new user message: %+v", msg)
		}
	}

	stop()
	if broker := al.currentQuestionBroker(); broker != nil && broker.pendingCount() != 0 {
		t.Fatalf("pending count after answered = %d, want 0", broker.pendingCount())
	}

	// 观测：asked 与 answered 事件都应出现（沿用 runtimeevents，不新增协议）。
	seen := map[string]bool{}
	eventDeadline := time.After(2 * time.Second)
	for !seen["agent.question.asked"] || !seen["agent.question.answered"] {
		select {
		case evt := <-eventsCh:
			seen[string(evt.Kind)] = true
		case <-eventDeadline:
			t.Fatalf("runtime events = %v, want asked+answered", seen)
		}
	}
}

func TestAskUserQuestionTimeout(t *testing.T) {
	provider := &askFlowProvider{
		askArgs: map[string]any{
			"question":        "需要你的确认",
			"timeout_seconds": float64(1),
		},
		final: "超时后继续",
	}
	al, msgBus := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})
	stop := startAskRun(t, al)

	publishAskInbound(t, msgBus, "pico", "chat-timeout", "开始")
	waitForAskOutbound(t, msgBus, "需要你的确认", 5*time.Second)
	waitForAskOutbound(t, msgBus, "超时后继续", 5*time.Second)

	if !findToolResultContaining(t, provider, "超时") {
		t.Fatalf("model did not receive timeout tool result; rounds=%v", provider.recordedRounds())
	}
	if broker := al.currentQuestionBroker(); broker == nil || broker.pendingCount() != 0 {
		t.Fatalf("pending count after timeout = %v, want 0", broker)
	}
	stop()
}

func TestAskUserQuestionStopCancelsPending(t *testing.T) {
	provider := &askFlowProvider{
		askArgs: map[string]any{
			"question":        "等待你回答",
			"timeout_seconds": float64(60),
		},
		final: "不应出现",
	}
	al, msgBus := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})
	stop := startAskRun(t, al)

	publishAskInbound(t, msgBus, "pico", "chat-stop", "开始")
	waitForAskOutbound(t, msgBus, "等待你回答", 5*time.Second)
	waitForQuestionPending(t, al, questionKey("pico", "chat-stop"), time.Second)

	// /stop 优先走既有 HardAbort 路径，并让等待返回 canceled。
	publishAskInbound(t, msgBus, "pico", "chat-stop", "/stop")

	reply := waitForAskOutbound(t, msgBus, "停止", 3*time.Second)
	if reply.Content == "" {
		t.Fatal("expected stop reply")
	}
	stopCancelDeadline := time.Now().Add(2 * time.Second)
	for {
		broker := al.currentQuestionBroker()
		if broker == nil || broker.pendingCount() == 0 {
			break
		}
		if time.Now().After(stopCancelDeadline) {
			t.Fatalf("pending question was not canceled by /stop (count=%d)", broker.pendingCount())
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
}

func TestAskUserQuestionTurnSourceAutonomyCanAsk(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "自主任务继续执行"}
	al, msgBus := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})
	stop := startAskRun(t, al)

	agent := al.GetRegistry().GetDefaultAgent()
	runDone := make(chan error, 1)
	go func() {
		_, _, _, err := al.runAgentLoop(context.Background(), agent, processOptions{
			Dispatch: DispatchRequest{
				SessionKey:  "autonomy:test-session",
				UserMessage: "自主任务：需要用户决策",
				InboundContext: &bus.InboundContext{
					Channel:  "pico",
					ChatID:   "chat-autonomy",
					ChatType: "direct",
					SenderID: "autonomy",
				},
			},
			DefaultResponse: "default",
			EnableSummary:   false,
			SendResponse:    true,
			TurnSource:      "autonomy",
		})
		runDone <- err
	}()

	waitForAskOutbound(t, msgBus, "请选择继续方式？", 5*time.Second)
	publishAskInbound(t, msgBus, "pico", "chat-autonomy", "继续")
	waitForAskOutbound(t, msgBus, "自主任务继续执行", 5*time.Second)

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("autonomy turn error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("autonomy turn did not finish")
	}
	if !findToolResultContaining(t, provider, "用户回答：继续") {
		t.Fatalf("autonomy turn did not receive answer; rounds=%v", provider.recordedRounds())
	}
	stop()
}

func TestAskUserQuestionNoValidTargetReturnsErrorImmediately(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "done"}
	al, _ := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})

	start := time.Now()
	result := al.askUserQuestion(context.Background(), integrationtools.AskRequest{
		Channel:  "",
		ChatID:   "chat-1",
		Question: "q",
		Timeout:  5 * time.Second,
	})
	if result.Status != integrationtools.AskStatusError {
		t.Fatalf("status = %q, want error", result.Status)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("no-target error must not block, took %v", elapsed)
	}

	// 内部 channel（system/cli/subagent）同样不是有效交互目标。
	result = al.askUserQuestion(context.Background(), integrationtools.AskRequest{
		Channel:  "system",
		ChatID:   "chat-1",
		Question: "q",
		Timeout:  5 * time.Second,
	})
	if result.Status != integrationtools.AskStatusError {
		t.Fatalf("internal channel status = %q, want error", result.Status)
	}
}

func TestAskUserQuestionDuplicatePendingReturnsErrorWithoutBlocking(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "done"}
	al, _ := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})
	key := questionKey("pico", "chat-dup")

	firstDone := make(chan integrationtools.AskResult, 1)
	go func() {
		firstDone <- al.askUserQuestion(context.Background(), integrationtools.AskRequest{
			Channel:       "pico",
			ChatID:        "chat-dup",
			SessionKey:    "session-dup",
			Question:      "第一个问题",
			AllowFreeText: true,
			Timeout:       5 * time.Second,
		})
	}()
	waitForQuestionPending(t, al, key, time.Second)

	start := time.Now()
	second := al.askUserQuestion(context.Background(), integrationtools.AskRequest{
		Channel:    "pico",
		ChatID:     "chat-dup",
		SessionKey: "session-dup",
		Question:   "第二个问题",
		Timeout:    5 * time.Second,
	})
	if second.Status != integrationtools.AskStatusError {
		t.Fatalf("duplicate status = %q, want error", second.Status)
	}
	if !strings.Contains(second.Message, "已有未回答") {
		t.Fatalf("duplicate message = %q, want 已有未回答 hint", second.Message)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("duplicate pending must not block, took %v", elapsed)
	}

	if !al.handlePendingQuestionInbound(bus.InboundMessage{Channel: "pico", ChatID: "chat-dup", Content: "继续"}) {
		t.Fatal("answer was not delivered to pending question")
	}
	select {
	case first := <-firstDone:
		if first.Status != integrationtools.AskStatusAnswered || first.Answer != "继续" {
			t.Fatalf("first question result = %+v, want answered 继续", first)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first question did not finish after answer")
	}
}

func TestAskUserQuestionMultipleChatsAreIsolated(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "done"}
	al, _ := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})

	type outcome struct {
		result integrationtools.AskResult
		err    error
	}
	firstDone := make(chan outcome, 1)
	secondDone := make(chan outcome, 1)
	go func() {
		firstDone <- outcome{result: al.askUserQuestion(context.Background(), integrationtools.AskRequest{
			Channel: "pico", ChatID: "chat-a", SessionKey: "s-a", Question: "A?", AllowFreeText: true, Timeout: 5 * time.Second,
		})}
	}()
	go func() {
		secondDone <- outcome{result: al.askUserQuestion(context.Background(), integrationtools.AskRequest{
			Channel: "pico", ChatID: "chat-b", SessionKey: "s-b", Question: "B?", AllowFreeText: true, Timeout: 5 * time.Second,
		})}
	}()
	waitForQuestionPending(t, al, questionKey("pico", "chat-a"), time.Second)
	waitForQuestionPending(t, al, questionKey("pico", "chat-b"), time.Second)

	if !al.handlePendingQuestionInbound(bus.InboundMessage{Channel: "pico", ChatID: "chat-b", Content: "回答B"}) {
		t.Fatal("answer for chat-b not delivered")
	}
	select {
	case got := <-secondDone:
		if got.err != nil || got.result.Status != integrationtools.AskStatusAnswered || got.result.Answer != "回答B" {
			t.Fatalf("chat-b result = %+v", got.result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat-b did not finish")
	}
	if broker := al.currentQuestionBroker(); !broker.hasPending(questionKey("pico", "chat-a")) {
		t.Fatal("chat-a pending must remain after chat-b answered")
	}

	if !al.handlePendingQuestionInbound(bus.InboundMessage{Channel: "pico", ChatID: "chat-a", Content: "回答A"}) {
		t.Fatal("answer for chat-a not delivered")
	}
	select {
	case got := <-firstDone:
		if got.err != nil || got.result.Status != integrationtools.AskStatusAnswered || got.result.Answer != "回答A" {
			t.Fatalf("chat-a result = %+v", got.result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat-a did not finish")
	}
}

func TestAskUserQuestionCleanupOnStopAndTurnEnd(t *testing.T) {
	provider := &askFlowProvider{askArgs: defaultAskArgs(), final: "done"}
	al, _ := newAskTestLoop(t, provider, func(cfg *config.Config) {
		cfg.Tools.AskUserQuestion.Enabled = true
	})

	// 回合结束清理：按 sessionKey 取消遗留 pending。
	turnDone := make(chan integrationtools.AskResult, 1)
	go func() {
		turnDone <- al.askUserQuestion(context.Background(), integrationtools.AskRequest{
			Channel: "pico", ChatID: "chat-cleanup", SessionKey: "session-cleanup", Question: "q", AllowFreeText: true, Timeout: time.Minute,
		})
	}()
	waitForQuestionPending(t, al, questionKey("pico", "chat-cleanup"), time.Second)
	if got := al.cancelQuestionsForSession("session-cleanup"); got != 1 {
		t.Fatalf("cancelQuestionsForSession() = %d, want 1", got)
	}
	select {
	case result := <-turnDone:
		if result.Status != integrationtools.AskStatusCanceled {
			t.Fatalf("turn-end cleanup status = %q, want canceled", result.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("turn-end cleanup did not unblock waiter")
	}

	// Stop 取消全部 pending。
	stopDone := make(chan integrationtools.AskResult, 1)
	go func() {
		stopDone <- al.askUserQuestion(context.Background(), integrationtools.AskRequest{
			Channel: "pico", ChatID: "chat-stop-all", SessionKey: "session-stop-all", Question: "q", AllowFreeText: true, Timeout: time.Minute,
		})
	}()
	waitForQuestionPending(t, al, questionKey("pico", "chat-stop-all"), time.Second)
	al.Stop()
	select {
	case result := <-stopDone:
		if result.Status != integrationtools.AskStatusCanceled {
			t.Fatalf("Stop cleanup status = %q, want canceled", result.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not unblock pending question")
	}
}
