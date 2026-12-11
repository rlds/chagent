package pico

// T-06 回归测试：pico 幂等表（sentMessageIDs / inboundSeen）的有界性、TTL 与
// O(1) 摊销淘汰（CHA-112，本次扩容为 65536 并改分片环形淘汰）。
// 覆盖：重复检测语义不变、过期后可重投、容量上限淘汰（不会无界增长）。

import (
	"fmt"
	"testing"
	"time"
)

func newAuditPicoChannel() *PicoChannel {
	return &PicoChannel{
		sentMessageIDs: newDedupTable(picoMaxSentMessageIDs, picoSentDedupTTL, picoDedupSweepThreshold),
		inboundSeen:    newDedupTable(picoMaxInboundSeen, picoInboundDedupTTL, picoDedupSweepThreshold),
	}
}

// TestAuditT06InboundDedupSemantics 修复不得改变重复检测语义。
func TestAuditT06InboundDedupSemantics(t *testing.T) {
	c := newAuditPicoChannel()
	if !c.acceptInboundMessage("sess-1", "msg-1") {
		t.Fatal("首次入站消息应被接受")
	}
	if c.acceptInboundMessage("sess-1", "msg-1") {
		t.Fatal("重复入站消息应被拒绝")
	}
	if !c.acceptInboundMessage("sess-1", "msg-2") {
		t.Fatal("不同消息应被接受")
	}
	if !c.acceptInboundMessage("sess-2", "msg-1") {
		t.Fatal("不同会话的同名消息应被接受")
	}
}

// TestAuditT06InboundSeenBounded 入站幂等表达到上限时必须淘汰，保证有界。
func TestAuditT06InboundSeenBounded(t *testing.T) {
	c := newAuditPicoChannel()
	// 走真实插入路径填满表，确保容量淘汰逻辑本身有界。
	for i := 0; i < picoMaxInboundSeen; i++ {
		c.acceptInboundMessage("fill", fmt.Sprintf("msg-%d", i))
	}

	c.acceptInboundMessage("sess", "new")
	if got := c.inboundSeen.len(); got > picoMaxInboundSeen {
		t.Fatalf("inboundSeen 大小 %d 超过上限 %d", got, picoMaxInboundSeen)
	}
	if !c.inboundSeen.seen("sess|new") {
		t.Fatal("新入站消息未写入幂等表")
	}
}

// TestAuditT06InboundExpiredSwept 超过 TTL 的条目应在分片阈值清理时被移除。
func TestAuditT06InboundExpiredSwept(t *testing.T) {
	c := newAuditPicoChannel()
	old := time.Now().Add(-picoInboundDedupTTL - time.Minute)
	// 全部过期项放在同一分片，触发该分片的阈值清理。
	shard := c.inboundSeen.shardFor("sess|fresh")
	shard.mu.Lock()
	shard.items = make(map[string]time.Time)
	for i := 0; i < c.inboundSeen.perShardSweeps; i++ {
		shard.items[fmt.Sprintf("stale-%d", i)] = old
	}
	shard.mu.Unlock()
	c.acceptInboundMessage("sess", "fresh")
	shard.mu.Lock()
	got := len(shard.items)
	shard.mu.Unlock()
	if got != 1 {
		t.Fatalf("过期清理后该分片应只剩 1 条，实际 %d", got)
	}
	if !c.inboundSeen.seen("sess|fresh") {
		t.Fatal("fresh 未写入幂等表")
	}
}

// TestAuditT06InboundExpiredAcceptedAgain 过期条目允许重投（刷新后重新登记）。
func TestAuditT06InboundExpiredAcceptedAgain(t *testing.T) {
	c := newAuditPicoChannel()
	if !c.acceptInboundMessage("s", "m") {
		t.Fatal("first should be accepted")
	}
	if c.acceptInboundMessage("s", "m") {
		t.Fatal("duplicate should be rejected")
	}
	shard := c.inboundSeen.shardFor("s|m")
	shard.mu.Lock()
	shard.items["s|m"] = time.Now().Add(-picoInboundDedupTTL - time.Minute)
	shard.mu.Unlock()
	if !c.acceptInboundMessage("s", "m") {
		t.Fatal("expired entry should be accepted again")
	}
}

// TestAuditT06SentMessageIDsBounded 已发送去重表同样必须有界。
func TestAuditT06SentMessageIDsBounded(t *testing.T) {
	c := newAuditPicoChannel()
	for i := 0; i < picoMaxSentMessageIDs; i++ {
		c.markSentMessageID("fill", fmt.Sprintf("msg-%d", i))
	}

	c.markSentMessageID("sess", "new")
	if got := c.sentMessageIDs.len(); got > picoMaxSentMessageIDs {
		t.Fatalf("sentMessageIDs 大小 %d 超过上限 %d", got, picoMaxSentMessageIDs)
	}
	if !c.sentMessageIDs.seen("sess|new") {
		t.Fatal("新消息未写入已发送表")
	}
}

// TestAuditT06SentMessageIDEmptyIgnored 空 messageID 不写表（保持原语义）。
func TestAuditT06SentMessageIDEmptyIgnored(t *testing.T) {
	c := newAuditPicoChannel()
	c.markSentMessageID("sess", "")
	c.markSentMessageID("sess", "   ")
	if got := c.sentMessageIDs.len(); got != 0 {
		t.Fatalf("空 message_id 不应写表，实际 %d 条", got)
	}
}
