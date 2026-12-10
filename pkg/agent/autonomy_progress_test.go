package agent

import (
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/taskstate"
)

func TestNextAutonomyDelayUsesDeferAndRoundDelay(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultAutonomyConfig()
	cfg.RoundDelayMS = 1000

	var state taskstate.State
	if got := nextAutonomyDelay(cfg, state, now); got != time.Second {
		t.Fatalf("delay without defer = %v, want 1s", got)
	}

	state.SetNextWakeup(now.Add(5 * time.Second))
	if got := nextAutonomyDelay(cfg, state, now); got != 5*time.Second {
		t.Fatalf("delay with defer = %v, want 5s", got)
	}

	state.SetNextWakeup(now.Add(time.Hour))
	if got := nextAutonomyDelay(cfg, state, now.Add(30*time.Minute)); got != 30*time.Minute {
		t.Fatalf("partial defer delay = %v, want 30m", got)
	}

	state.SetNextWakeup(now.Add(-time.Second))
	if got := nextAutonomyDelay(cfg, state, now); got != time.Second {
		t.Fatalf("expired defer delay = %v, want 1s", got)
	}
}

func TestTurnMadeProgressUsesMutatingTools(t *testing.T) {
	if turnMadeProgress(nil) {
		t.Fatal("nil turnState must not report progress")
	}

	ts := &turnState{}
	ts.recordToolExecution("read_file", true, "", nil)
	if turnMadeProgress(ts) {
		t.Fatal("read-only tool must not count as progress")
	}

	ts.recordToolExecution("write_file", false, "err", nil)
	if turnMadeProgress(ts) {
		t.Fatal("failed mutating tool must not count as progress")
	}

	ts.recordToolExecution("write_file", true, "", nil)
	if !turnMadeProgress(ts) {
		t.Fatal("successful write_file must count as progress")
	}
}

func TestAdvanceAutonomyRoundProgressEvidenceResetsNoProgress(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultAutonomyConfig()
	cfg.NoProgressRounds = 3

	state := taskstate.State{
		Version:          taskstate.StateVersion,
		Objective:        "demo",
		Phase:            taskstate.PhaseActive,
		Round:            2,
		MaxRounds:        20,
		LastProgressAt:   now.Add(-time.Minute),
		NoProgressRounds: 2,
		UpdatedAt:        now,
	}

	next, schedule, reason := advanceAutonomyRoundGuarded(state, cfg, now, true)
	if !schedule || reason != "" {
		t.Fatalf("progress turn should schedule next round, schedule=%v reason=%v", schedule, reason)
	}
	if next.NoProgressRounds != 0 {
		t.Fatalf("progress turn NoProgressRounds = %d, want 0", next.NoProgressRounds)
	}
	if !next.LastProgressAt.After(now.Add(-time.Minute)) {
		t.Fatalf("progress turn must refresh LastProgressAt, got %v", next.LastProgressAt)
	}
}

func TestAdvanceAutonomyRoundWithoutProgressBlocksAfterThreshold(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultAutonomyConfig()
	cfg.NoProgressRounds = 3

	state := taskstate.State{
		Version:        taskstate.StateVersion,
		Objective:      "demo",
		Phase:          taskstate.PhaseActive,
		Round:          1,
		MaxRounds:      20,
		LastProgressAt: now.Add(-time.Minute),
		UpdatedAt:      now,
	}

	var schedule bool
	var reason AutonomyRoundReason
	for i := 0; i < 3; i++ {
		state, schedule, reason = advanceAutonomyRoundGuarded(state, cfg, now.Add(time.Duration(i)*time.Second), false)
		if !schedule {
			break
		}
	}
	if schedule {
		t.Fatal("three no-progress rounds must stop scheduling")
	}
	if reason != AutonomyRoundReasonNoProgress {
		t.Fatalf("reason = %v, want %v", reason, AutonomyRoundReasonNoProgress)
	}
	if state.Phase != taskstate.PhaseBlocked {
		t.Fatalf("phase = %v, want blocked", state.Phase)
	}
}
