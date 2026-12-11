package bus

// 本次容量放大回归：总线缓冲 64 → 1024/1024/512（只放大突发吸收上限）。

import "testing"

func TestDefaultBusBufferCapacities(t *testing.T) {
	mb := NewMessageBus()
	defer mb.Close()

	stats := mb.Stats()
	if stats.Inbound.Capacity != 1024 {
		t.Fatalf("入站缓冲容量 = %d, want 1024", stats.Inbound.Capacity)
	}
	if stats.Outbound.Capacity != 1024 {
		t.Fatalf("出站缓冲容量 = %d, want 1024", stats.Outbound.Capacity)
	}
	if stats.OutboundMedia.Capacity != 512 {
		t.Fatalf("媒体缓冲容量 = %d, want 512", stats.OutboundMedia.Capacity)
	}
}
