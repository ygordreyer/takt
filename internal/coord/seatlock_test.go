package coord

import (
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// Stale probes, a rename and a new coordinator keep a machine's locks.
func TestAMachineKeepsItsSeatLocks(t *testing.T) {
	c := labelFleet(t)
	stale, _, _ := c.store.GetMachine("home")
	if err := c.SetSeatLocks("home", []string{"one=~/turn.lock", "two=/x"}, "a test"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSeatLocks("home", []string{"two="}, "a test"); err != nil {
		t.Fatal(err)
	}
	stale.LastProbeAt = time.Now()
	if err := c.store.UpsertMachine(stale); err != nil {
		t.Fatal(err)
	}
	if err := c.store.RenameMachine("home", "attic"); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := c.store.GetMachine("attic"); !slices.Equal(m.SeatLocks, []string{"one=~/turn.lock"}) {
		t.Fatalf("after a stale probe and a rename: %v", m.SeatLocks)
	}
	if err := c.SetSeatLocks("nowhere", []string{"one=/x"}, "a test"); err == nil {
		t.Error("a machine that isn't there got a lock")
	}
}

// A job that came too late for the lock goes back to the queue under every
// rerun policy, and off that machine: until a probe says it is free when
// somebody has it or it can't be made, for a while when no probe would.
func TestATakenSeatLockSendsTheJobBack(t *testing.T) {
	for _, policy := range []string{model.RerunBeforeStart, model.RerunNever, model.RerunAlways} {
		for name, state := range map[string]model.SeatLockState{"held": {Held: "who: me"}, "trouble": {Trouble: "no such folder"}, "unseen": {Trouble: "permission denied"}} {
			t.Run(policy+"/"+name, func(t *testing.T) {
				c, j, m := onceJob(t, policy, &model.Launch{Machine: "m1", Acked: true})
				j.Seats = map[string]int{"one": 1}
				if err := c.SetSeatLocks("m1", []string{"one=~/turn.lock"}, "a test"); err != nil {
					t.Fatal(err)
				}
				c.completeJobExecution(t.Context(), j, m, worker.ExecResult{ExitCode: 1, InfraError: worker.LaunchVoid + ": its seat lock is taken",
					SeatLocked: &worker.SeatLockedOut{Seat: "one", SeatLockState: state, Unseen: name == "unseen"}}, 0, io.Discard)
				cur, _, _ := c.store.GetJob(j.ID)
				if cur.State != model.StateQueued || cur.ExitCode != 0 || cur.Retries != 0 || cur.LaunchUsed() || cur.Attempt() != 1 {
					t.Fatalf("%s, exit %d, %d retries, attempt %d, launch %+v", cur.State, cur.ExitCode, cur.Retries, cur.Attempt(), cur.Launch)
				}
				stored, _, _ := c.store.GetMachine("m1")
				if stored.SeatLocked["one"] != state || slices.Contains(cur.TriedMachines, "m1") != (name == "unseen") {
					t.Errorf("%+v, tried %v", stored.SeatLocked, cur.TriedMachines)
				}
			})
		}
	}
}

func TestWaitForASeatLock(t *testing.T) {
	m := model.Machine{Name: "m1", OS: "linux", Cores: 8, MemTotalMB: 32768, MemAvailMB: 30000, Online: true, ProvesGone: true, LocksSeats: true,
		Features: []string{"linux", "linux-native"}, SeatLocks: []string{"one=/turn"},
		SeatLocked: map[string]model.SeatLockState{"one": {Held: "who: me, 2 cores free, VMs already"}}}
	j := model.Job{ID: "a", Isolation: "native", Needs: model.Needs{Cores: 1, MemMB: 64, Features: []string{"linux-native"}}, Seats: map[string]int{"one": 1}}
	words := func() waitWords {
		return waitWordsFor(j, []model.MachineStatus{{Machine: m}}, map[string]sched.Usage{}, "", nil, false, time.Now())
	}
	if w := words(); w.person || !strings.Contains(w.why, "who: me") || w.short != "Waits for the seat lock on m1" {
		t.Errorf("held: %+v", w)
	}
	m.SeatLocked["one"] = model.SeatLockState{Trouble: "permission denied"}
	if w := words(); !w.person || !strings.Contains(w.why, "permission denied") {
		t.Errorf("can't be made: %+v", w)
	}
	j.Borrowed = map[string]string{"one": "outer-r0"}
	if w := words(); !strings.Contains(w.why, "has room") {
		t.Errorf("its seat is another job's: %+v", w)
	}
	j.Borrowed, m.SeatLocked, m.LocksSeats = nil, nil, false
	if w := words(); !strings.Contains(w.why, "too old") {
		t.Errorf("an old worker: %+v", w)
	}
}
