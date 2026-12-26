package main

import (
	"testing"
	"time"
)

// Only a wait on a person seen without a break counts: not the time the
// coordinator didn't answer, nor the time this computer slept.
func TestStuckWait(t *testing.T) {
	var s stuckWait
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	step := func(needs bool, after time.Duration, want bool) {
		t.Helper()
		if at = at.Add(after); s.long(needs, at) != want {
			t.Errorf("at %s: long is %v", at.Format(time.TimeOnly), !want)
		}
	}
	const tick = 10 * time.Second
	step(true, 0, false)
	step(true, tick, false)
	step(true, 3*time.Hour, false) // slept
	step(true, tick, false)
	step(false, tick, false)
	step(true, tick, false)
	step(true, tick, false)
	step(true, tick, false)
	step(true, tick, true)
	s.unknown()
	step(true, tick, false)
}
