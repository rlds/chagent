package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
)

// slowSystemTurnMarker 标记模拟“慢 system 回合”的消息内容。
const slowSystemTurnMarker = "SLOW_SYSTEM_TURN"

// blockingSystemTurnProvider 是一个测试替身：
//   - 收到 system 通知（内容包含 slowSystemTurnMarker）时阻塞，直到测试放行；
//   - 收到普通用户消息时立即返回，并通知测试其回合已开始。
//
// 它用于测量“慢 system 回合”是否会阻塞主循环接收用户入站消息。
type blockingSystemTurnProvider struct {
	systemStarted chan struct{}
	systemRelease chan struct{}
	userStarted   chan struct{}

	systemOnce sync.Once
	userOnce   sync.Once

	mu          sync.Mutex
	systemCalls int
	userCalls   int
}

func newBlockingSystemTurnProvider() *blockingSystemTurnProvider {
	return &blockingSystemTurnProvider{
		systemStarted: make(chan struct{}),
		systemRelease: make(chan struct{}),
		userStarted:   make(chan struct{}),
	}
}

func (p *blockingSystemTurnProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	tools []providers.ToolDefinition,
	model string,
	opts map[string]any,
) (*providers.LLMResponse, error) {
	isSystemTurn := false
	for _, msg := range messages {
		if strings.Contains(msg.Content, slowSystemTurnMarker) {
			isSystemTurn = true
			break
		}
	}

	if isSystemTurn {
		p.mu.Lock()
		p.systemCalls++
		p.mu.Unlock()
		p.systemOnce.Do(func() { close(p.systemStarted) })

		select {
		case <-p.systemRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &providers.LLMResponse{Content: "system turn reply"}, nil
	}

	p.mu.Lock()
	p.userCalls++
	p.mu.Unlock()
	p.userOnce.Do(func() { close(p.userStarted) })

	return &providers.LLMResponse{Content: "user reply"}, nil
}

func (p *blockingSystemTurnProvider) GetDefaultModel() string { return "test-model" }

func (p *blockingSystemTurnProvider) counts() (systemCalls, userCalls int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.systemCalls, p.userCalls
}

func newNotificationFlowTestConfig(t *testing.T) *config.Config {
	t.Helper()

	return &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         t.TempDir(),
				ModelName:         "test-model",
				MaxTokens:         4096,
				MaxToolIterations: 10,
				// 保持与默认配置一致的并发容量，避免用户轮被单槽位信号量排队
				// 干扰“主循环是否被阻塞”的测量。
				MaxParallelTurns: 4,
			},
		},
	}
}

// TestRun_SystemNotificationDoesNotBlockUserInbound 是 T-FLOW-01 的验收用例：
// 慢 system 回合进行期间，用户入站消息必须在 200ms 内开始被处理，且 system
// 通知最终只被处理一次。
//
// 修复前（system 消息在 Run 主 goroutine 中同步 processMessageSync）：
// 主循环被慢 system 回合占用，用户消息只能等到 system 回合结束，本用例失败。
func TestRun_SystemNotificationDoesNotBlockUserInbound(t *testing.T) {
	cfg := newNotificationFlowTestConfig(t)
	msgBus := bus.NewMessageBus()
	defer msgBus.Close()

	provider := newBlockingSystemTurnProvider()
	al := NewAgentLoop(cfg, msgBus, provider)
	defer al.Close()

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- al.Run(runCtx) }()
	defer func() {
		cancelRun()
		select {
		case err := <-runDone:
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Run() to exit")
		}
	}()

	// 等待主循环启动。
	time.Sleep(50 * time.Millisecond)

	// 1) 发布 system 通知（模拟异步工具回调发布的结果）。
	if err := msgBus.PublishInbound(context.Background(), bus.InboundMessage{
		Context: bus.InboundContext{
			Channel:  "system",
			ChatID:   "telegram:chat-system",
			ChatType: "direct",
			SenderID: "async:job_run",
		},
		Content: slowSystemTurnMarker + " background job finished",
	}); err != nil {
		t.Fatalf("PublishInbound(system) error = %v", err)
	}

	// 等待 system 回合真正开始（此时后台 worker 正在执行慢回合）。
	select {
	case <-provider.systemStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("system turn did not start within 2s")
	}

	// 2) 慢 system 回合仍在执行时发布用户消息，测量其回合开始延迟。
	userMsg := bus.InboundMessage{
		Context: bus.InboundContext{
			Channel:  "telegram",
			ChatID:   "chat-user",
			ChatType: "direct",
			SenderID: "user-1",
		},
		Channel:  "telegram",
		ChatID:   "chat-user",
		SenderID: "user-1",
		Content:  "hello from user",
	}
	start := time.Now()
	if err := msgBus.PublishInbound(context.Background(), userMsg); err != nil {
		t.Fatalf("PublishInbound(user) error = %v", err)
	}

	select {
	case <-provider.userStarted:
		elapsed := time.Since(start)
		if elapsed > 200*time.Millisecond {
			t.Fatalf("用户入站被慢 system 回合阻塞：latency = %v, want <= 200ms", elapsed)
		}
		t.Logf("用户入站开始处理延迟 = %v", elapsed)
	case <-time.After(1 * time.Second):
		t.Fatal("用户回合在 1s 内未开始：慢 system 回合阻塞了主循环")
	}

	// 3) 放行 system 回合，断言 system 通知最终被处理且只处理一次。
	close(provider.systemRelease)

	deadline := time.After(2 * time.Second)
	for {
		systemCalls, userCalls := provider.counts()
		if systemCalls >= 1 && userCalls >= 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for turns: systemCalls=%d userCalls=%d", systemCalls, userCalls)
		case <-time.After(10 * time.Millisecond):
		}
	}

	// 等待 system 回合的回复发布，确认整轮完成。
	receivedSystemReply := false
	replyDeadline := time.After(2 * time.Second)
	for !receivedSystemReply {
		select {
		case outbound := <-msgBus.OutboundChan():
			if strings.Contains(outbound.Content, "system turn reply") {
				receivedSystemReply = true
			}
		case <-replyDeadline:
			t.Fatal("timed out waiting for system turn reply outbound message")
		}
	}

	// 再给一段时间，确认没有重复执行 system 回合。
	time.Sleep(150 * time.Millisecond)
	systemCalls, _ := provider.counts()
	if systemCalls != 1 {
		t.Fatalf("system 通知应被处理一次，实际 calls = %d", systemCalls)
	}
}

// ---------------------------------------------------------------------------
// 队列单测：有界 / 合并 / 重试 / 超时丢弃 / Stop 清理
// ---------------------------------------------------------------------------

func testSystemNotification(content string) bus.InboundMessage {
	return bus.InboundMessage{
		Context: bus.InboundContext{
			Channel:  "system",
			ChatID:   "telegram:chat-1",
			ChatType: "direct",
			SenderID: "async:job_run",
		},
		Content: content,
	}
}

func takeWithTimeout(t *testing.T, q *notificationQueue, timeout time.Duration) (*notificationItem, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return q.take(ctx)
}

func TestNotificationQueue_BoundedDropsOldestWhenFull(t *testing.T) {
	q := newNotificationQueue(2)

	if !q.enqueue(testSystemNotification("first"), "s1", "s1|a") {
		t.Fatal("enqueue(first) = false")
	}
	if !q.enqueue(testSystemNotification("second"), "s1", "s1|b") {
		t.Fatal("enqueue(second) = false")
	}
	if !q.enqueue(testSystemNotification("third"), "s1", "s1|c") {
		t.Fatal("enqueue(third) = false")
	}

	stats := q.stats()
	if stats.QueueDepth != 2 {
		t.Fatalf("QueueDepth = %d, want 2 (bounded)", stats.QueueDepth)
	}
	if stats.Enqueued != 3 || stats.Dropped != 1 {
		t.Fatalf("Enqueued/Dropped = %d/%d, want 3/1", stats.Enqueued, stats.Dropped)
	}

	first, ok := takeWithTimeout(t, q, time.Second)
	if !ok || first.msg.Content != "second" {
		t.Fatalf("first dequeued = %+v, want second (oldest first dropped)", first)
	}
	second, ok := takeWithTimeout(t, q, time.Second)
	if !ok || second.msg.Content != "third" {
		t.Fatalf("second dequeued = %+v, want third", second)
	}
}

func TestNotificationQueue_MergesSameSessionSourceWhenFull(t *testing.T) {
	q := newNotificationQueue(2)

	if !q.enqueue(testSystemNotification("keep-a"), "s1", "s1|a") {
		t.Fatal("enqueue(keep-a) = false")
	}
	if !q.enqueue(testSystemNotification("keep-b"), "s1", "s1|b") {
		t.Fatal("enqueue(keep-b) = false")
	}
	// 队列已满：同来源（mergeKey 相同）应合并为最新一条，不丢弃。
	if !q.enqueue(testSystemNotification("latest-a"), "s1", "s1|a") {
		t.Fatal("enqueue(latest-a) = false")
	}

	stats := q.stats()
	if stats.QueueDepth != 2 {
		t.Fatalf("QueueDepth = %d, want 2", stats.QueueDepth)
	}
	if stats.Merged != 1 || stats.Dropped != 0 {
		t.Fatalf("Merged/Dropped = %d/%d, want 1/0", stats.Merged, stats.Dropped)
	}

	first, ok := takeWithTimeout(t, q, time.Second)
	if !ok || first.msg.Content != "keep-b" {
		t.Fatalf("first dequeued = %+v, want keep-b", first)
	}
	second, ok := takeWithTimeout(t, q, time.Second)
	if !ok || second.msg.Content != "latest-a" {
		t.Fatalf("second dequeued = %+v, want latest-a（旧同源通知已合并）", second)
	}
}

func TestNotificationRetryDelayBackoff(t *testing.T) {
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 400 * time.Millisecond},
		{4, 800 * time.Millisecond},
		{9, 25*time.Second + 600*time.Millisecond},
		{10, 30 * time.Second},
		{50, 30 * time.Second},
	}
	for _, tc := range cases {
		if got := notificationRetryDelay(tc.attempt); got != tc.want {
			t.Fatalf("notificationRetryDelay(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestNotificationQueue_RetryRequeuesWithDelay(t *testing.T) {
	q := newNotificationQueue(4)
	if !q.enqueue(testSystemNotification("busy"), "s1", "s1|a") {
		t.Fatal("enqueue = false")
	}
	item, ok := takeWithTimeout(t, q, time.Second)
	if !ok {
		t.Fatal("take = false")
	}

	start := time.Now()
	if !q.retry(item) {
		t.Fatal("retry = false, want true")
	}
	if item.attempts != 1 {
		t.Fatalf("attempts = %d, want 1", item.attempts)
	}
	if delay := time.Until(item.readyAt); delay < 80*time.Millisecond || delay > 200*time.Millisecond {
		t.Fatalf("首次重试延迟 = %v, want ≈100ms", delay)
	}

	requeued, ok := takeWithTimeout(t, q, time.Second)
	if !ok {
		t.Fatal("retried item not taken")
	}
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Fatalf("重试项过早被取出：elapsed = %v", elapsed)
	}
	if requeued.msg.Content != "busy" || requeued.attempts != 1 {
		t.Fatalf("requeued = %+v, want busy/attempts=1", requeued)
	}
	if stats := q.stats(); stats.Retried != 1 {
		t.Fatalf("Retried = %d, want 1", stats.Retried)
	}
}

func TestNotificationQueue_RetryDropsAfterMaxAttempts(t *testing.T) {
	q := newNotificationQueue(4)
	if !q.enqueue(testSystemNotification("busy"), "s1", "s1|a") {
		t.Fatal("enqueue = false")
	}
	item, ok := takeWithTimeout(t, q, time.Second)
	if !ok {
		t.Fatal("take = false")
	}

	item.attempts = notificationRetryMaxAttempts
	if q.retry(item) {
		t.Fatal("retry = true, want false after max attempts")
	}
	stats := q.stats()
	if stats.Dropped != 1 {
		t.Fatalf("Dropped = %d, want 1", stats.Dropped)
	}
	if stats.QueueDepth != 0 {
		t.Fatalf("QueueDepth = %d, want 0", stats.QueueDepth)
	}
}

func TestNotificationQueue_RetryDropsWhenDeadlineExceeded(t *testing.T) {
	q := newNotificationQueue(4)
	if !q.enqueue(testSystemNotification("busy"), "s1", "s1|a") {
		t.Fatal("enqueue = false")
	}
	item, ok := takeWithTimeout(t, q, time.Second)
	if !ok {
		t.Fatal("take = false")
	}

	item.deadline = time.Now().Add(-time.Second)
	if q.retry(item) {
		t.Fatal("retry = true, want false after deadline exceeded")
	}
	if stats := q.stats(); stats.Dropped != 1 {
		t.Fatalf("Dropped = %d, want 1", stats.Dropped)
	}
}

func TestNotificationQueue_StopClearsAndUnblocksWorker(t *testing.T) {
	q := newNotificationQueue(4)
	if !q.enqueue(testSystemNotification("a"), "s1", "s1|a") {
		t.Fatal("enqueue(a) = false")
	}
	if !q.enqueue(testSystemNotification("b"), "s1", "s1|b") {
		t.Fatal("enqueue(b) = false")
	}

	if !q.start(context.Background()) {
		t.Fatal("start = false")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer q.workerExited()
		for {
			if _, ok := q.take(q.workContext()); !ok {
				return
			}
		}
	}()

	// 等待 worker 把两条通知取走并阻塞在空队列上。
	deadline := time.Now().Add(time.Second)
	for q.stats().QueueDepth > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	cleared := q.stop()
	if cleared != 0 {
		// 已取走的两条不计入 cleared；只断言队列被清空。
		t.Logf("stop cleared = %d", cleared)
	}
	if stats := q.stats(); stats.QueueDepth != 0 {
		t.Fatalf("QueueDepth = %d, want 0 after stop", stats.QueueDepth)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker take() 未被 stop 唤醒")
	}

	if q.enqueue(testSystemNotification("late"), "s1", "s1|late") {
		t.Fatal("enqueue after stop = true, want false")
	}
	if stats := q.stats(); stats.Dropped == 0 {
		t.Fatal("Dropped = 0, want > 0 for enqueue-after-stop")
	}
	if !q.wait(0) {
		t.Fatal("wait(0) = false, want true after worker exited")
	}
}

func TestNotificationQueue_StopClearsPendingItems(t *testing.T) {
	q := newNotificationQueue(4)
	if !q.enqueue(testSystemNotification("a"), "s1", "s1|a") {
		t.Fatal("enqueue(a) = false")
	}
	item, ok := takeWithTimeout(t, q, time.Second)
	if !ok {
		t.Fatal("take = false")
	}
	if !q.retry(item) {
		t.Fatal("retry = false")
	}

	if cleared := q.stop(); cleared != 1 {
		t.Fatalf("stop cleared = %d, want 1 (delayed retry item)", cleared)
	}
	if stats := q.stats(); stats.QueueDepth != 0 {
		t.Fatalf("QueueDepth = %d, want 0 after stop", stats.QueueDepth)
	}
	if _, ok := takeWithTimeout(t, q, 100*time.Millisecond); ok {
		t.Fatal("take after stop = true, want false")
	}
}

// ---------------------------------------------------------------------------
// 集成：会话忙时后台重试，不阻塞主循环
// ---------------------------------------------------------------------------

func TestRun_SystemNotificationRetriesWhileSessionBusy(t *testing.T) {
	cfg := newNotificationFlowTestConfig(t)
	msgBus := bus.NewMessageBus()
	defer msgBus.Close()

	provider := newBlockingSystemTurnProvider()

	al := NewAgentLoop(cfg, msgBus, provider)
	defer al.Close()

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- al.Run(runCtx) }()
	defer func() {
		cancelRun()
		select {
		case err := <-runDone:
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Run() to exit")
		}
	}()

	time.Sleep(50 * time.Millisecond)

	// 预留默认 agent 主会话，模拟该系统会话正处于活动轮次中。
	systemMsg := bus.InboundMessage{
		Context: bus.InboundContext{
			Channel:  "system",
			ChatID:   "telegram:chat-system",
			ChatType: "direct",
			SenderID: "async:job_run",
		},
		Channel:  "system",
		ChatID:   "telegram:chat-system",
		SenderID: "async:job_run",
		Content:  slowSystemTurnMarker + " retry test",
	}
	sessionKey := al.systemNotificationSessionKey(systemMsg)
	placeholder := &turnState{turnID: makePendingTurnID(sessionKey, al.turnSeq.Add(1)), phase: TurnPhaseSetup}
	if _, loaded := al.activeTurnStates.LoadOrStore(sessionKey, placeholder); loaded {
		t.Fatal("failed to reserve session for busy test")
	}

	if err := msgBus.PublishInbound(context.Background(), systemMsg); err != nil {
		t.Fatalf("PublishInbound(system) error = %v", err)
	}

	// 会话忙时 worker 不得阻塞：通知应被重新入队等待，而非执行回合。
	q := al.currentNotificationQueue()
	if q == nil {
		t.Fatal("notification queue = nil")
	}
	retryDeadline := time.Now().Add(2 * time.Second)
	for {
		if stats := q.stats(); stats.Retried > 0 {
			break
		}
		if time.Now().After(retryDeadline) {
			t.Fatalf("Retried = 0 after 2s, want > 0 while session busy; stats = %+v", q.stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if systemCalls, _ := provider.counts(); systemCalls != 0 {
		t.Fatalf("session 忙时 system 回合已执行 %d 次，want 0", systemCalls)
	}

	// 释放会话：重试项应在有限退避内被处理一次。
	al.activeTurnStates.Delete(sessionKey)
	select {
	case <-provider.systemStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("system turn did not start within retry budget")
	}

	close(provider.systemRelease)
	deadline := time.Now().Add(2 * time.Second)
	for {
		systemCalls, _ := provider.counts()
		if systemCalls == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("systemCalls = %d, want 1", systemCalls)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// 集成：Stop/关闭时停止 worker 并清空队列，不泄漏 goroutine
// ---------------------------------------------------------------------------

func TestRun_StopCleansUpNotificationWorker(t *testing.T) {
	cfg := newNotificationFlowTestConfig(t)
	msgBus := bus.NewMessageBus()
	defer msgBus.Close()

	provider := newBlockingSystemTurnProvider()
	al := NewAgentLoop(cfg, msgBus, provider)
	defer al.Close()

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- al.Run(runCtx) }()

	time.Sleep(50 * time.Millisecond)

	if err := msgBus.PublishInbound(context.Background(), bus.InboundMessage{
		Context: bus.InboundContext{
			Channel:  "system",
			ChatID:   "telegram:chat-system",
			ChatType: "direct",
			SenderID: "async:job_run",
		},
		Content: slowSystemTurnMarker + " shutdown test",
	}); err != nil {
		t.Fatalf("PublishInbound(system) error = %v", err)
	}

	select {
	case <-provider.systemStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("system turn did not start within 2s")
	}

	q := al.currentNotificationQueue()
	if q == nil {
		t.Fatal("notification queue = nil")
	}

	// 取消 Run 上下文：慢 system 回合应被取消，Run 与后台 worker 均退出。
	cancelRun()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run() did not exit after cancellation: notification worker leaked")
	}

	if !q.wait(0) {
		t.Fatal("notification worker still running after Run() exited")
	}
	if stats := q.stats(); stats.QueueDepth != 0 {
		t.Fatalf("QueueDepth = %d, want 0 after stop", stats.QueueDepth)
	}
}
