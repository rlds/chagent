package pico

// 本次性能改造的单测：内部常量、每连接写泵、update 合并、慢消费者隔离、
// 分片幂等表的有界淘汰。

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rlds/chagent/pkg/channels"
)

func newUpdateMessage(messageID, content string) PicoMessage {
	return PicoMessage{
		Type: TypeMessageUpdate,
		Payload: map[string]any{
			"message_id":      messageID,
			PayloadKeyContent: content,
		},
	}
}

// TestPicoInternalLimitsFixed 内部性能常量为固定值且不依赖配置。
func TestPicoInternalLimitsFixed(t *testing.T) {
	if PicoOutboundRate != 200 || PicoOutboundBurst != 100 {
		t.Fatalf("出站限流常量 = %d/%d, want 200/100", PicoOutboundRate, PicoOutboundBurst)
	}
	if PicoWorkerShards != 8 {
		t.Fatalf("PicoWorkerShards = %d, want 8", PicoWorkerShards)
	}
	if PicoWriteQueue != 4096 {
		t.Fatalf("PicoWriteQueue = %d, want 4096", PicoWriteQueue)
	}
	if PicoRecvBuffer != 16384 {
		t.Fatalf("PicoRecvBuffer = %d, want 16384", PicoRecvBuffer)
	}
}

// TestPicoUpgraderUsesRecvBuffer 读帧缓冲使用内部常量 16384。
func TestPicoUpgraderUsesRecvBuffer(t *testing.T) {
	ch := newTestPicoChannel(t)
	if got := ch.upgrader.ReadBufferSize; got != PicoRecvBuffer {
		t.Fatalf("ReadBufferSize = %d, want %d", got, PicoRecvBuffer)
	}
}

// TestPicoConnEnqueueMergesUpdates 同一 message_id 的排队 update 原地合并，
// 不新增帧（写泵只写最新内容）。
func TestPicoConnEnqueueMergesUpdates(t *testing.T) {
	pc := &picoConn{id: "conn-merge", conn: &websocket.Conn{}}
	pc.initQueue()

	if err := pc.enqueue(newUpdateMessage("msg-1", "v1"), nil); err != nil {
		t.Fatalf("first update enqueue: %v", err)
	}
	if err := pc.enqueue(newUpdateMessage("msg-1", "v2"), nil); err != nil {
		t.Fatalf("merged update enqueue: %v", err)
	}
	if got := len(pc.sendq); got != 1 {
		t.Fatalf("合并后队列长度 = %d, want 1", got)
	}

	item := <-pc.sendq
	msg, _ := pc.takeQueuedItem(item)
	if got := msg.Payload[PayloadKeyContent]; got != "v2" {
		t.Fatalf("合并后内容 = %v, want v2", got)
	}
	pc.pendingMu.Lock()
	pending := len(pc.pendingUpdates)
	pc.pendingMu.Unlock()
	if pending != 0 {
		t.Fatalf("写出后 pendingUpdates 应清空，实际 %d", pending)
	}

	// 同 id 的新 update 在写出后重新排队（不会被永久吞掉）。
	if err := pc.enqueue(newUpdateMessage("msg-1", "v3"), nil); err != nil {
		t.Fatalf("post-write update enqueue: %v", err)
	}
	item = <-pc.sendq
	msg, _ = pc.takeQueuedItem(item)
	if got := msg.Payload[PayloadKeyContent]; got != "v3" {
		t.Fatalf("新 update 内容 = %v, want v3", got)
	}
}

// TestPicoConnEnqueueQueueFullSemantics 队列满：update 丢弃不报错关闭，
// create 返回队列满错误（由渠道按慢消费者隔离策略关闭连接）。
func TestPicoConnEnqueueQueueFullSemantics(t *testing.T) {
	pc := &picoConn{id: "conn-full", conn: &websocket.Conn{}}
	pc.initQueue()
	for i := 0; i < PicoWriteQueue; i++ {
		pc.sendq <- &picoSendItem{msg: PicoMessage{Type: TypeMessageCreate}}
	}

	if err := pc.enqueue(newUpdateMessage("msg-new", "v1"), nil); !errors.Is(err, errPicoWriteQueueFull) {
		t.Fatalf("满队列 update 错误 = %v, want errPicoWriteQueueFull", err)
	}
	if got := pc.droppedUpdates.Load(); got != 1 {
		t.Fatalf("droppedUpdates = %d, want 1", got)
	}

	createMsg := PicoMessage{Type: TypeMessageCreate, Payload: map[string]any{"message_id": "m"}}
	if err := pc.enqueue(createMsg, nil); !errors.Is(err, errPicoWriteQueueFull) {
		t.Fatalf("满队列 create 错误 = %v, want errPicoWriteQueueFull", err)
	}
	if pc.closed.Load() {
		t.Fatal("channels 层才负责关闭连接；picoConn.enqueue 不应自行关闭")
	}
}

// TestBroadcastCreateQueueFullClosesSlowConsumer create 满时关闭该连接并计数，
// 同时广播返回失败（无 monitor 可回退）。
func TestBroadcastCreateQueueFullClosesSlowConsumer(t *testing.T) {
	ch := newTestPicoChannel(t)
	ch.SetRunning(true)

	clientConn, _, cleanup := newTestPicoWebSocket(t)
	defer cleanup()
	pc := &picoConn{id: "slow", sessionID: "s-slow", conn: clientConn}
	pc.initQueue()
	for i := 0; i < PicoWriteQueue; i++ {
		pc.sendq <- &picoSendItem{msg: PicoMessage{Type: TypeMessageCreate}}
	}
	ch.connsMu.Lock()
	ch.connections[pc.id] = pc
	ch.sessionConnections[pc.sessionID] = map[string]*picoConn{pc.id: pc}
	ch.connsMu.Unlock()

	err := ch.broadcastToSession("pico:s-slow", PicoMessage{
		Type:    TypeMessageCreate,
		Payload: map[string]any{"message_id": "msg-slow", "content": "x"},
	})
	if err == nil {
		t.Fatal("满队列 create 广播应返回错误")
	}
	if !errors.Is(err, channels.ErrSendFailed) {
		t.Fatalf("error = %v, want ErrSendFailed", err)
	}
	if got := ch.slowConsumerCloses.Load(); got != 1 {
		t.Fatalf("slowConsumerCloses = %d, want 1", got)
	}
	if !pc.closed.Load() {
		t.Fatal("慢消费者连接应被关闭")
	}
}

// TestDedupTableShardedBounded O(1) 摊销淘汰：超出容量后仍保持上限且最新项可用。
func TestDedupTableShardedBounded(t *testing.T) {
	table := newDedupTable(128, time.Minute, 16)
	for i := 0; i < 1000; i++ {
		table.mark(fmt.Sprintf("key-%d", i))
	}
	if got := table.len(); got > 128 {
		t.Fatalf("分片表长度 %d 超过容量 128", got)
	}
	if !table.seen("key-999") {
		t.Fatal("最新插入项应存在")
	}
	table.delete("key-999")
	if table.seen("key-999") {
		t.Fatal("delete 后不应再命中")
	}
}

// TestDedupTableTTLExpiry 过期条目视为未见过（允许重投）。
func TestDedupTableTTLExpiry(t *testing.T) {
	table := newDedupTable(128, 10*time.Millisecond, 16)
	if !table.accept("k") {
		t.Fatal("首次应接受")
	}
	if table.accept("k") {
		t.Fatal("有效期内重复应拒绝")
	}
	time.Sleep(15 * time.Millisecond)
	if !table.accept("k") {
		t.Fatal("过期后应重新接受")
	}
}

// TestPicoConnTakeAndEnqueueKeepsLatestUpdate 回归 P2-2（最后一帧丢失）：
// takeQueuedItem 必须在同一把 pendingMu 下完成“取帧 + 清登记”。否则新 update
// 可能合并进已取走的队列项，写泵写出旧内容、最新帧被静默丢弃。
func TestPicoConnTakeAndEnqueueKeepsLatestUpdate(t *testing.T) {
	pc := &picoConn{id: "conn-race", conn: &websocket.Conn{}}
	pc.initQueue()
	if err := pc.enqueue(newUpdateMessage("msg-race", "v1"), nil); err != nil {
		t.Fatalf("enqueue v1: %v", err)
	}
	item := <-pc.sendq

	// 先占住 pendingMu，再让 enqueue(v2) 与 takeQueuedItem 竞争：
	// 两者都阻塞在 pendingMu 上，释放后按到达顺序唤醒。
	pc.pendingMu.Lock()
	enqueued := make(chan struct{})
	go func() {
		_ = pc.enqueue(newUpdateMessage("msg-race", "v2"), nil)
		close(enqueued)
	}()
	time.Sleep(10 * time.Millisecond)
	taken := make(chan PicoMessage, 1)
	go func() {
		msg, _ := pc.takeQueuedItem(item)
		taken <- msg
	}()
	time.Sleep(10 * time.Millisecond)
	pc.pendingMu.Unlock()

	<-enqueued
	written := <-taken
	if got := written.Payload[PayloadKeyContent]; got == "v2" {
		return
	}
	// 若写出的仍是旧值，queue 中必须重新排队了最新帧（不能被永久吞掉）。
	select {
	case queued := <-pc.sendq:
		if got := queued.msg.Payload[PayloadKeyContent]; got == "v2" {
			return
		}
		t.Fatalf("最新帧被丢弃：写泵写出 %v，队列中为 %v", written.Payload[PayloadKeyContent], queued.msg.Payload[PayloadKeyContent])
	default:
		t.Fatalf("最新帧被丢弃：写泵写出 %v 且队列为空", written.Payload[PayloadKeyContent])
	}
}
