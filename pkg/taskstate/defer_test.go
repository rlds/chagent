package taskstate

import (
	"encoding/json"
	"testing"
	"time"
)

func TestStateNextWakeupAndDelay(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var s State

	if got := s.WakeupDelay(now); got != 0 {
		t.Fatalf("zero state WakeupDelay = %v, want 0", got)
	}

	s.SetNextWakeup(now.Add(5 * time.Second))
	if got := s.WakeupDelay(now); got != 5*time.Second {
		t.Fatalf("WakeupDelay = %v, want 5s", got)
	}
	if got := s.WakeupDelay(now.Add(10 * time.Second)); got != 0 {
		t.Fatalf("expired WakeupDelay = %v, want 0", got)
	}

	s.ClearNextWakeup()
	if !s.NextWakeupAt.IsZero() {
		t.Fatalf("NextWakeupAt = %v, want zero after clear", s.NextWakeupAt)
	}
}

func TestStateNextWakeupJSONBackwardCompatible(t *testing.T) {
	// 旧状态 JSON 不含 next_wakeup_at 时必须能正常加载（零值语义）。
	legacy := []byte(`{"version":1,"objective":"demo","phase":"active","round":1,"max_rounds":20,"updated_at":"2026-12-10T12:00:00Z"}`)
	var s State
	if err := json.Unmarshal(legacy, &s); err != nil {
		t.Fatalf("unmarshal legacy state: %v", err)
	}
	if !s.NextWakeupAt.IsZero() {
		t.Fatalf("legacy NextWakeupAt = %v, want zero", s.NextWakeupAt)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.SetNextWakeup(now.Add(time.Minute))
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	var round State
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatalf("unmarshal roundtrip: %v", err)
	}
	if !round.NextWakeupAt.Equal(s.NextWakeupAt) {
		t.Fatalf("roundtrip NextWakeupAt = %v, want %v", round.NextWakeupAt, s.NextWakeupAt)
	}
}
