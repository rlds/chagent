package agent

import (
	"context"
	"testing"
	"time"
)

func TestTurnSlotsResize(t *testing.T) {
	slots := newTurnSlots(2)
	if got := slots.Limit(); got != 2 {
		t.Fatalf("Limit = %d, want 2", got)
	}
	release1, ok := slots.acquire(context.Background())
	if !ok {
		t.Fatal("first acquire failed")
	}
	release2, ok := slots.acquire(context.Background())
	if !ok {
		t.Fatal("second acquire failed")
	}

	// 缩容：在途仍可继续，新获取会被阻塞。
	slots.SetLimit(1)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, ok := slots.acquire(ctx); ok {
		t.Fatal("acquire after shrink should block until release")
	}

	release1()
	release2()
	release3, ok := slots.acquire(context.Background())
	if !ok {
		t.Fatal("acquire after release failed")
	}

	// 扩容：新获取立即成功。
	slots.SetLimit(3)
	release4, ok := slots.acquire(context.Background())
	if !ok {
		t.Fatal("acquire after grow failed")
	}
	release3()
	release4()
}

func TestTurnSlotsZeroNormalizesToOne(t *testing.T) {
	if got := newTurnSlots(0).Limit(); got != 1 {
		t.Fatalf("Limit = %d, want 1", got)
	}
}
