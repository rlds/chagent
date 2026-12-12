package agent

// 本次性能改造的单测：并行上限规则、活跃 LLM 预算、steering 队列上限、
// execution.report 分片、capabilities 纯新增字段。

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/providers"
)

// TestEffectiveParallelTurnsRules 校验显式 1/2/100/800/801 与非法值边界。
func TestEffectiveParallelTurnsRules(t *testing.T) {
	tests := []struct {
		name string
		cfg  int
		want int
	}{
		{"未配置 0 回落默认", 0, DefaultParallelTurns},
		{"显式串行 1", 1, 1},
		{"显式 2", 2, 2},
		{"显式默认 100", 100, 100},
		{"显式硬上限 800", MaxParallelTurnsHardCap, MaxParallelTurnsHardCap},
		{"超过硬上限 801 收敛", MaxParallelTurnsHardCap + 1, MaxParallelTurnsHardCap},
		{"负值回落默认", -1, DefaultParallelTurns},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := effectiveParallelTurns(tt.cfg); got != tt.want {
				t.Fatalf("effectiveParallelTurns(%d) = %d, want %d", tt.cfg, got, tt.want)
			}
		})
	}
}

// TestNewAgentLoopParallelBudget 启动时尊重显式并发配置，活跃预算仍受内部硬上限约束。
func TestNewAgentLoopParallelBudget(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Agents.Defaults.MaxParallelTurns = 100

	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockProvider{})
	if al.turnSlots.Limit() != 100 {
		t.Fatalf("turnSlots.Limit() = %d, want 100", al.turnSlots.Limit())
	}
	if al.activeTurns.Limit() != OptimalActiveTurns {
		t.Fatalf("activeTurns.Limit() = %d, want %d", al.activeTurns.Limit(), OptimalActiveTurns)
	}

	// 显式串行语义保留。
	serialCfg := config.DefaultConfig()
	serialCfg.Agents.Defaults.Workspace = t.TempDir()
	serialCfg.Agents.Defaults.MaxParallelTurns = 1
	serial := NewAgentLoop(serialCfg, bus.NewMessageBus(), &mockProvider{})
	if serial.turnSlots.Limit() != 1 {
		t.Fatalf("显式串行 turnSlots.Limit() = %d, want 1", serial.turnSlots.Limit())
	}
}

// TestActiveTurnsBudgetCapsConcurrent 活跃预算与入口并行取 min：
// 入口 1200 个槽位 + 活跃 5 个预算时，真正并发执行的回合数不超过 5。
func TestActiveTurnsBudgetCapsConcurrent(t *testing.T) {
	turnSlots := newTurnSlots(1200)
	activeTurns := newTurnSlots(5)

	var running atomic.Int32
	var maxRunning atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			releaseSlot, ok := turnSlots.acquire(context.Background())
			if !ok {
				return
			}
			defer releaseSlot()
			releaseActive, ok := activeTurns.acquire(context.Background())
			if !ok {
				return
			}
			defer releaseActive()

			current := running.Add(1)
			for {
				prev := maxRunning.Load()
				if current <= prev || maxRunning.CompareAndSwap(prev, current) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			running.Add(-1)
		}()
	}
	wg.Wait()
	if got := maxRunning.Load(); got > 5 {
		t.Fatalf("并发执行回合数 %d 超过活跃预算 5", got)
	}
	if got := maxRunning.Load(); got < 2 {
		t.Fatalf("测试未观察到并发（max=%d），检查 acquire 逻辑", got)
	}
}

// TestSteeringQueueLimitDropsOldest 超限丢弃最旧消息并计数。
func TestSteeringQueueLimitDropsOldest(t *testing.T) {
	sq := newSteeringQueue(SteeringOneAtATime)
	for i := 0; i < SteeringMaxQueue+10; i++ {
		if err := sq.pushScope("scope-1", providers.Message{Role: "user", Content: "msg-" + strconv.Itoa(i)}); err != nil {
			t.Fatalf("push: %v", err)
		}
	}
	if got := sq.lenScope("scope-1"); got != SteeringMaxQueue {
		t.Fatalf("队列长度 = %d, want %d", got, SteeringMaxQueue)
	}
	if got := sq.droppedCount(); got != 10 {
		t.Fatalf("dropped = %d, want 10", got)
	}
	first := sq.dequeueScope("scope-1")
	if len(first) != 1 || first[0].Content != "msg-10" {
		t.Fatalf("最旧消息应被丢弃，队首 = %+v", first)
	}
}

// TestCapabilitySnapshotAddsPicoFields capabilities 响应纯新增 pico 能力字段。
func TestCapabilitySnapshotAddsPicoFields(t *testing.T) {
	al, _, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()
	snapshot := al.CapabilitySnapshot(context.Background())

	if !snapshot.PicoMultiplex || !snapshot.PicoPayloadSession ||
		!snapshot.PicoMonitorFallback || !snapshot.PicoAck || !snapshot.PicoInboundDedupe {
		t.Fatalf("pico 能力字段应全为 true: %+v", snapshot)
	}
	if snapshot.MaxActiveTurns != OptimalActiveTurns {
		t.Fatalf("MaxActiveTurns = %d, want %d", snapshot.MaxActiveTurns, OptimalActiveTurns)
	}

	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{
		`"pico_multiplex"`, `"pico_payload_session"`, `"pico_monitor_fallback"`,
		`"pico_ack"`, `"pico_inbound_dedupe"`,
	} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("capabilities JSON 缺少字段 %s: %s", key, string(raw))
		}
	}
}

// TestExecutionReportSinkShardedAndEnlarged execution.report 分片 sink 与容量放大。
func TestExecutionReportSinkShardedAndEnlarged(t *testing.T) {
	cfg := config.DefaultConfig()
	ch := &fakeExecutionReportChannel{}
	al, sink := newExecutionReportTestLoop(t, cfg, ch)
	_ = al

	if got := len(sink.shards); got != executionReportShards {
		t.Fatalf("分片数 = %d, want %d", got, executionReportShards)
	}
	total := 0
	for _, shard := range sink.shards {
		total += cap(shard.queue)
	}
	if total < executionReportQueueSize {
		t.Fatalf("分片队列总容量 = %d, want >= %d", total, executionReportQueueSize)
	}
	if executionReportDedupMax != 8192 {
		t.Fatalf("去重表容量 = %d, want 8192", executionReportDedupMax)
	}
	if executionReportQueueSize != 2048 {
		t.Fatalf("队列容量 = %d, want 2048", executionReportQueueSize)
	}
}

// TestExecutionReportShardDistribution 不同 chatID 的 job 分布到分片队列。
func TestExecutionReportShardDistribution(t *testing.T) {
	cfg := config.DefaultConfig()
	ch := &fakeExecutionReportChannel{block: make(chan struct{})}
	_, sink := newExecutionReportTestLoop(t, cfg, ch)
	// 阻塞 deliver，保证 job 停留在各自分片队列中。
	for i := 0; i < 12; i++ {
		sink.enqueue(executionReportJob{
			Channel: "pico",
			ChatID:  "pico:session-" + strconv.Itoa(i),
			Payload: map[string]any{executionReportKeyEventID: "evt-" + strconv.Itoa(i)},
		})
	}
	deadline := time.Now().Add(time.Second)
	used := 0
	for time.Now().Before(deadline) {
		used = 0
		for _, shard := range sink.shards {
			if len(shard.queue) > 0 {
				used++
			}
		}
		if used > 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(ch.block)
	if used < 2 {
		t.Fatalf("12 条不同会话上报只命中 %d 个分片", used)
	}
}

// TestEnsureTurnConcurrencySemRoot 根回合也初始化 SubTurn 并发信号量，
// 沿用既有 subturn.max_concurrent 配置（未配置时用默认 5）。
func TestEnsureTurnConcurrencySemRoot(t *testing.T) {
	al, _, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()

	ts := &turnState{}
	al.ensureTurnConcurrencySem(ts)
	if ts.concurrencySem == nil {
		t.Fatal("根回合 concurrencySem 未初始化")
	}
	if got := cap(ts.concurrencySem); got != defaultMaxConcurrentSubTurns {
		t.Fatalf("根回合 concurrencySem 容量 = %d, want %d", got, defaultMaxConcurrentSubTurns)
	}

	// 已初始化的子回合信号量不被覆盖。
	child := &turnState{concurrencySem: make(chan struct{}, 2)}
	al.ensureTurnConcurrencySem(child)
	if got := cap(child.concurrencySem); got != 2 {
		t.Fatalf("既有 concurrencySem 被覆盖，容量 = %d, want 2", got)
	}
}
