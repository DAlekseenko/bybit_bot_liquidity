package storage

import (
	"testing"
	"time"
)

// TestTestnetPlanStampTime проверяет включительную свежесть сверки и исключительный конец разрешения.
func TestTestnetPlanStampTime(t *testing.T) {
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	s := testnetPlanStamp{runID: "run", planHash: "plan", configHash: "cfg", control: ControlState{Revision: 7, Mode: "ACTIVE"}, observedAt: at, maxAge: time.Minute}
	a := TestnetPlanApproval{RunID: "run", PlanHash: "plan", ConfigHash: "cfg", ControlRevision: 7, Until: at.Add(2 * time.Minute)}
	for _, v := range []struct {
		at time.Time
		ok bool
	}{{at.Add(-time.Nanosecond), false}, {at, true}, {at.Add(time.Minute), true}, {at.Add(time.Minute + time.Nanosecond), false}} {
		if got := s.accepts(a, v.at); got != v.ok {
			t.Fatal(v, got)
		}
	}
	a.Until = at.Add(time.Minute)
	if s.accepts(a, a.Until) || !s.accepts(a, a.Until.Add(-time.Nanosecond)) {
		t.Fatal("ошибка границы разрешения")
	}
}
