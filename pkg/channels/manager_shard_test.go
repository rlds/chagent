package channels

// 本次性能改造的单测：pico 内部限流与 worker 分片、按 chatID 保序、
// 被流式抑制的 final 不消耗 limiter。

import (
	"context"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/rlds/chagent/pkg/bus"
)

// mockPicoPolicyChannel 是带 pico 内部策略的渠道替身。
type mockPicoPolicyChannel struct {
	*mockChannel
	rateVal float64
	burst   int
	shards  int
}

func (m *mockPicoPolicyChannel) OutboundRateLimit() (float64, int) {
	return m.rateVal, m.burst
}

func (m *mockPicoPolicyChannel) OutboundWorkerShards() int { return m.shards }

func newMockPicoPolicyChannel() *mockPicoPolicyChannel {
	return &mockPicoPolicyChannel{
		mockChannel: &mockChannel{},
		rateVal:     200,
		burst:       100,
		shards:      8,
	}
}

// TestNewChannelWorkerPicoUsesInternalPolicy pico 忽略通用 channelRateConfig，
// 直接使用渠道内部常量（200 msg/s，burst 100）。
func TestNewChannelWorkerPicoUsesInternalPolicy(t *testing.T) {
	ch := newMockPicoPolicyChannel()
	w := newChannelWorker("pico", ch, "pico")
	if got := w.limiter.Limit(); got != rate.Limit(200) {
		t.Fatalf("pico limiter rate = %v, want 200", got)
	}
	if got := w.limiter.Burst(); got != 100 {
		t.Fatalf("pico limiter burst = %d, want 100", got)
	}
}

// TestNewChannelWorkersShardsOnlyPico 仅 pico 分片为 8，其他渠道保持单 worker。
func TestNewChannelWorkersShardsOnlyPico(t *testing.T) {
	picoWorkers := newChannelWorkers("pico", newMockPicoPolicyChannel(), "pico")
	if len(picoWorkers) != 8 {
		t.Fatalf("pico 分片数 = %d, want 8", len(picoWorkers))
	}
	for i, w := range picoWorkers {
		if got := w.limiter.Limit(); got != rate.Limit(200) {
			t.Fatalf("分片 %d limiter rate = %v, want 200", i, got)
		}
	}

	plain := newChannelWorkers("telegram", &mockChannel{}, "telegram")
	if len(plain) != 1 {
		t.Fatalf("非 pico 渠道 worker 数 = %d, want 1", len(plain))
	}
	if got := plain[0].limiter.Limit(); got != rate.Limit(channelRateConfig["telegram"]) {
		t.Fatalf("telegram limiter rate = %v, want %v", got, channelRateConfig["telegram"])
	}
}

// TestWorkerShardForStableAndSpread 同一 chat 恒落同一分片（保序），不同 chat 分散。
func TestWorkerShardForStableAndSpread(t *testing.T) {
	workers := make([]*channelWorker, 8)
	for i := range workers {
		workers[i] = &channelWorker{}
	}
	first := workerShardFor(workers, "pico:chat-42")
	if first == nil {
		t.Fatal("workerShardFor returned nil")
	}
	for i := 0; i < 50; i++ {
		if got := workerShardFor(workers, "pico:chat-42"); got != first {
			t.Fatal("同一 chat 应恒落同一分片")
		}
	}
	seen := map[*channelWorker]struct{}{}
	for i := 0; i < 200; i++ {
		seen[workerShardFor(workers, "pico:chat-"+string(rune('a'+i%26))+string(rune('0'+i/26)))] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("不同 chat 未分散到多个分片，only %d", len(seen))
	}
}

// TestDispatchOutboundShardsByChatID 同一 chat 的消息进入同一分片且保持顺序。
func TestDispatchOutboundShardsByChatID(t *testing.T) {
	mb := bus.NewMessageBus()
	defer mb.Close()

	ch := newMockPicoPolicyChannel()
	workers := newChannelWorkers("pico", ch, "pico")
	m := &Manager{
		channels: map[string]Channel{"pico": ch},
		workers:  map[string][]*channelWorker{"pico": workers},
		bus:      mb,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.dispatchOutbound(ctx)

	pubCtx, pubCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer pubCancel()
	for _, content := range []string{"first", "second"} {
		if err := mb.PublishOutbound(pubCtx, testOutboundMessage(bus.OutboundMessage{
			Channel: "pico",
			ChatID:  "pico:same-chat",
			Content: content,
		})); err != nil {
			t.Fatalf("PublishOutbound: %v", err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	var target *channelWorker
	var contents []string
	for time.Now().Before(deadline) {
		target = workerShardFor(workers, "pico:same-chat")
		if target == nil || len(target.queue) < 2 {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		contents = nil
		for len(target.queue) > 0 {
			contents = append(contents, (<-target.queue).Content)
		}
		break
	}
	if len(contents) != 2 {
		t.Fatalf("同一 chat 应投递到同一分片共 2 条，实际 %d", len(contents))
	}
	if contents[0] != "first" || contents[1] != "second" {
		t.Fatalf("同 chat 顺序 = %v, want [first second]", contents)
	}
}

// TestSendWithRetryPreSendHandledSkipsLimiter 被 preSend 处理（占位符编辑）
// 的 final 不应消耗 limiter：把 limiter 令牌耗尽后仍能立即返回。
func TestSendWithRetryPreSendHandledSkipsLimiter(t *testing.T) {
	m := newTestManager()
	ch := &mockChannel{}
	m.channels["test"] = ch
	w := &channelWorker{
		ch:      ch,
		limiter: rate.NewLimiter(rate.Every(time.Hour), 1),
	}
	if !w.limiter.Allow() {
		t.Fatal("test setup: expected initial token")
	}
	m.RecordPlaceholder("test", "chat-1", "ph-1")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	msgIDs, ok := m.sendWithRetry(ctx, "test", w, testOutboundMessage(bus.OutboundMessage{
		Channel: "test",
		ChatID:  "chat-1",
		Content: "hi",
	}))
	if !ok {
		t.Fatal("preSend 已处理的 final 应返回成功")
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("preSend 处理路径不应等待 limiter，耗时 %s", elapsed)
	}
	if len(msgIDs) != 1 || msgIDs[0] != "ph-1" {
		t.Fatalf("msgIDs = %v, want [ph-1]", msgIDs)
	}
	if len(ch.sentMessages) != 0 {
		t.Fatal("preSend 处理后不应再调用 Send")
	}
}
