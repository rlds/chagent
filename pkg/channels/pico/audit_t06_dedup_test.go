package pico

// T-06 回归测试：pico 幂等表（sentMessageIDs / inboundSeen）的有界性与摊销清理（CHA-112）。
// 覆盖：重复检测语义不变、过期清理、容量上限淘汰（不会无界增长）。

import (
	"fmt"
	"testing"
	"time"
)

func newAuditPicoChannel() *PicoChannel {
	return &PicoChannel{
		sentMessageIDs: make(map[string]time.Time),
		inboundSeen:    make(map[string]time.Time),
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
	now := time.Now()
	// 使用未过期时间戳预置满表，确保淘汰路径（而非 TTL 清理）生效。
	for i := 0; i < picoMaxInboundSeen; i++ {
		c.inboundSeen[fmt.Sprintf("old-%d", i)] = now.Add(-time.Minute)
	}
	c.acceptInboundMessage("sess", "new")
	if got := len(c.inboundSeen); got > picoMaxInboundSeen {
		t.Fatalf("inboundSeen 大小 %d 超过上限 %d", got, picoMaxInboundSeen)
	}
	if _, ok := c.inboundSeen["sess|new"]; !ok {
		t.Fatal("新入站消息未写入幂等表")
	}
}

// TestAuditT06InboundExpiredSwept 超过 TTL 的条目应在阈值清理时被移除。
func TestAuditT06InboundExpiredSwept(t *testing.T) {
	c := newAuditPicoChannel()
	old := time.Now().Add(-picoInboundDedupTTL - time.Minute)
	for i := 0; i < picoDedupSweepThreshold; i++ {
		c.inboundSeen[fmt.Sprintf("stale-%d", i)] = old
	}
	c.acceptInboundMessage("sess", "fresh")
	if len(c.inboundSeen) != 1 {
		t.Fatalf("过期清理后应只剩 1 条，实际 %d", len(c.inboundSeen))
	}
}

// TestAuditT06SentMessageIDsBounded 已发送去重表同样必须有界。
func TestAuditT06SentMessageIDsBounded(t *testing.T) {
	c := newAuditPicoChannel()
	now := time.Now()
	for i := 0; i < picoMaxSentMessageIDs; i++ {
		c.sentMessageIDs[fmt.Sprintf("old-%d", i)] = now.Add(-time.Minute)
	}
	c.markSentMessageID("sess", "new")
	if got := len(c.sentMessageIDs); got > picoMaxSentMessageIDs {
		t.Fatalf("sentMessageIDs 大小 %d 超过上限 %d", got, picoMaxSentMessageIDs)
	}
	if _, ok := c.sentMessageIDs["sess|new"]; !ok {
		t.Fatal("新消息未写入已发送表")
	}
}

// TestAuditT06SentMessageIDEmptyIgnored 空 messageID 不写表（保持原语义）。
func TestAuditT06SentMessageIDEmptyIgnored(t *testing.T) {
	c := newAuditPicoChannel()
	c.markSentMessageID("sess", "")
	c.markSentMessageID("sess", "   ")
	if len(c.sentMessageIDs) != 0 {
		t.Fatalf("空 message_id 不应写表，实际 %d 条", len(c.sentMessageIDs))
	}
}
