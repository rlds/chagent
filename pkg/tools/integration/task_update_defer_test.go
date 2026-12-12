package integrationtools

import (
	"testing"
	"time"
)

func TestTaskUpdateDeferSetsNextWakeup(t *testing.T) {
	env := newTaskTestEnv(t, nil)
	ctx := env.humanCtx()

	start := env.execUpdate(t, ctx, map[string]any{"action": "start", "objective": "等待外部任务"})
	if start.IsError {
		t.Fatalf("start failed: %s", start.ForLLM)
	}

	res := env.execUpdate(t, ctx, map[string]any{"action": "defer", "delay_seconds": 5})
	if res.IsError {
		t.Fatalf("defer failed: %s", res.ForLLM)
	}
	state := env.requireState(t)
	want := env.now.Add(5 * time.Second)
	if !state.NextWakeupAt.Equal(want) {
		t.Fatalf("NextWakeupAt = %v, want %v", state.NextWakeupAt, want)
	}
	if state.Round != 0 {
		t.Fatalf("defer must not advance round, got %d", state.Round)
	}
}

func TestTaskUpdateDeferClampsToMax(t *testing.T) {
	env := newTaskTestEnv(t, func(opts *TaskToolOptions) {
		opts.DeferMaxSeconds = 10
	})
	ctx := env.humanCtx()
	if res := env.execUpdate(t, ctx, map[string]any{"action": "start", "objective": "x"}); res.IsError {
		t.Fatalf("start failed: %s", res.ForLLM)
	}
	if res := env.execUpdate(t, ctx, map[string]any{"action": "defer", "delay_seconds": 999}); res.IsError {
		t.Fatalf("defer failed: %s", res.ForLLM)
	}
	state := env.requireState(t)
	if got := state.NextWakeupAt.Sub(env.now); got != 10*time.Second {
		t.Fatalf("clamped delay = %v, want 10s", got)
	}
}

func TestTaskUpdateDeferRejectsInvalid(t *testing.T) {
	env := newTaskTestEnv(t, nil)
	ctx := env.humanCtx()

	if res := env.execUpdate(t, ctx, map[string]any{"action": "defer", "delay_seconds": 5}); !res.IsError {
		t.Fatal("defer without task should fail")
	}

	if res := env.execUpdate(t, ctx, map[string]any{"action": "start", "objective": "x"}); res.IsError {
		t.Fatalf("start failed: %s", res.ForLLM)
	}
	if res := env.execUpdate(t, ctx, map[string]any{"action": "defer"}); !res.IsError {
		t.Fatal("defer without delay_seconds should fail")
	}
	if res := env.execUpdate(t, ctx, map[string]any{"action": "defer", "delay_seconds": 0}); !res.IsError {
		t.Fatal("defer with zero delay should fail")
	}
	if res := env.execUpdate(t, ctx, map[string]any{"action": "pause"}); res.IsError {
		t.Fatalf("pause failed: %s", res.ForLLM)
	}
	if res := env.execUpdate(t, ctx, map[string]any{"action": "defer", "delay_seconds": 5}); !res.IsError {
		t.Fatal("defer on paused task should fail")
	}
}
