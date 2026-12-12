package channels

// T-02 回归测试：出站 dispatcher 的 per-channel 背压隔离（CHA-104、CHA-100）。
// 目标：单个慢渠道不得阻塞全局 dispatcher，其它渠道照常发送；溢流满时按有界策略丢弃
// 并上报失败；同一渠道内消息顺序保持。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
)

// auditChannel 是可记录内容、可注入阻塞行为的测试渠道（仅用于组件级回归；
// 端到端链路由 M2 的真实网关验证覆盖）。
type auditChannel struct {
	BaseChannel

	mu       sync.Mutex
	received []string
	sendFn   func(ctx context.Context, msg bus.OutboundMessage) error
}

func (c *auditChannel) Send(ctx context.Context, msg bus.OutboundMessage) ([]string, error) {
	c.mu.Lock()
	c.received = append(c.received, msg.Content)
	c.mu.Unlock()
	if c.sendFn != nil {
		return nil, c.sendFn(ctx, msg)
	}
	return nil, nil
}

func (c *auditChannel) Start(context.Context) error { return nil }
func (c *auditChannel) Stop(context.Context) error  { return nil }

func (c *auditChannel) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.received))
	copy(out, c.received)
	return out
}

func (c *auditChannel) waitFor(t *testing.T, want int, timeout time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		got := c.snapshot()
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待渠道收到 %d 条消息超时，实际 %d 条: %v", want, len(got), got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newAuditManager(t *testing.T) *Manager {
	t.Helper()
	m := newTestManager()
	// 明确的关闭上下文，避免测试之间互相影响
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = m.StopAll(stopCtx)
	})
	if err := m.StartAll(ctx); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	return m
}

func publishOutbound(t *testing.T, m *Manager, channel, content string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.bus.PublishOutbound(ctx, testOutboundMessage(bus.OutboundMessage{
		Channel: channel,
		ChatID:  "chat-" + channel,
		Content: content,
	})); err != nil {
		t.Fatalf("PublishOutbound(%s/%s): %v", channel, content, err)
	}
}

// TestAuditT02SlowChannelDoesNotBlockOthers 验证：慢渠道阻塞时，其它渠道仍能正常发送。
// 修复前 dispatcher 会阻塞在 `w.queue <- msg`（队列仅 16），快速渠道消息永远得不到处理。
func TestAuditT02SlowChannelDoesNotBlockOthers(t *testing.T) {
	m := newTestManager()
	block := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(block) }) }
	defer release()

	slow := &auditChannel{sendFn: func(ctx context.Context, msg bus.OutboundMessage) error {
		<-block
		return nil
	}}
	fast := &auditChannel{}
	m.channels["slow"] = slow
	m.channels["fast"] = fast

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.StartAll(ctx); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	defer func() {
		release()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = m.StopAll(stopCtx)
	}()

	// 打满慢渠道：worker 队列 16 + 溢流缓冲，足以让 dispatcher 进入溢流模式。
	for i := 0; i < 64; i++ {
		publishOutbound(t, m, "slow", "slow-msg")
	}
	// 慢渠道第一个消息已阻塞在 Send 中。
	time.Sleep(100 * time.Millisecond)

	// 关键断言：快速渠道仍能收到消息。
	publishOutbound(t, m, "fast", "fast-hello")
	got := fast.waitFor(t, 1, 3*time.Second)
	if got[0] != "fast-hello" {
		t.Fatalf("fast 渠道收到 %q，期望 fast-hello", got[0])
	}
}

// TestAuditT02OrderPreservedWhenOverflowEngaged 验证：进入溢流模式后，
// 同一渠道的消息顺序仍然保持（不能因为分流而乱序）。
func TestAuditT02OrderPreservedWhenOverflowEngaged(t *testing.T) {
	m := newTestManager()
	block := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(block) }) }
	defer release()

	slow := &auditChannel{sendFn: func(ctx context.Context, msg bus.OutboundMessage) error {
		<-block // 首条消息阻塞，迫使后续进入队列 + 溢流缓冲
		return nil
	}}
	m.channels["slow"] = slow

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.StartAll(ctx); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	defer func() {
		release()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = m.StopAll(stopCtx)
	}()

	const total = 60
	for i := 0; i < total; i++ {
		publishOutbound(t, m, "slow", "m-"+itoa(i))
	}
	time.Sleep(150 * time.Millisecond)
	release()

	got := slow.waitFor(t, total, 10*time.Second)
	for i := 0; i < total; i++ {
		want := "m-" + itoa(i)
		if got[i] != want {
			t.Fatalf("第 %d 条消息顺序错误：got %q want %q", i, got[i], want)
		}
	}
}

// TestAuditT02OverflowDropKeepsDispatcherAlive 验证：队列与溢流缓冲都满时，
// 消息被有界丢弃并上报，但 dispatcher 不阻塞、不退出，其它渠道继续可用。
func TestAuditT02OverflowDropKeepsDispatcherAlive(t *testing.T) {
	m := newTestManager()
	block := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(block) }) }
	defer release()

	slow := &auditChannel{sendFn: func(ctx context.Context, msg bus.OutboundMessage) error {
		<-block
		return nil
	}}
	fast := &auditChannel{}
	m.channels["slow"] = slow
	m.channels["fast"] = fast

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.StartAll(ctx); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	defer func() {
		release()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		_ = m.StopAll(stopCtx)
	}()

	// 超过 worker 队列(16) + 溢流(512) 的总量，必然触发丢弃。
	overflowTotal := defaultChannelQueueSize + defaultChannelOverflowSize + 40
	for i := 0; i < overflowTotal; i++ {
		publishOutbound(t, m, "slow", "fill")
	}

	// dispatcher 必须仍然存活：快速渠道可正常发送。
	publishOutbound(t, m, "fast", "after-overflow")
	got := fast.waitFor(t, 1, 3*time.Second)
	if got[0] != "after-overflow" {
		t.Fatalf("溢流后 fast 渠道收到 %q，期望 after-overflow", got[0])
	}
}

// itoa 避免引入 strconv 以保持测试文件依赖最小。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
