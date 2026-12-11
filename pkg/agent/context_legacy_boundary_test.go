package agent

import (
	"testing"

	"github.com/rlds/chagent/pkg/providers"
)

// TestDropOldestTurnsUntilFit_NoTurnBoundaries 回归：stable 无任何回合边界时
// 不得对空 turns 执行 [1:]，应原样保留且不丢弃。
func TestDropOldestTurnsUntilFit_NoTurnBoundaries(t *testing.T) {
	stable := []providers.Message{
		{Role: "assistant", Content: "no user boundary"},
		{Role: "tool", Content: "tool result"},
	}
	protected := []providers.Message{{Role: "user", Content: "current"}}
	kept, dropped, droppedTurns := dropOldestTurnsUntilFit(stable, protected, func([]providers.Message) bool {
		return true
	})
	if len(dropped) != 0 || droppedTurns != 0 {
		t.Fatalf("dropped=%v turns=%d, want none", dropped, droppedTurns)
	}
	if len(kept) != len(stable)+len(protected) {
		t.Fatalf("kept len=%d, want %d", len(kept), len(stable)+len(protected))
	}
}
