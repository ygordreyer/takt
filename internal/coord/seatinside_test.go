package coord

import (
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// placedInside runs one tick's look at the seats for queued, and starts what
// gets one on machine.
func placedInside(t *testing.T, c *Coordinator, machine string, queued ...model.Job) (started []string, waiting map[string]string) {
	t.Helper()
	machines, err := c.store.ListMachines()
	if err != nil {
		t.Fatal(err)
	}
	var js []model.Job
	for _, q := range queued {
		if j, ok, _ := c.store.GetJob(q.ID); ok && j.State == model.StateQueued {
			js = append(js, j)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rest, waiting := c.waitForSeatsLocked(js, machines, nil)
	for _, r := range rest {
		j, _, _ := c.store.GetJob(r.ID)
		j.State, j.Machine, j.StartedAt = model.StateRunning, machine, time.Now()
		if why := c.startLocked(j); why != "" {
			waiting[j.ID] = why
			continue
		}
		started = append(started, j.ID)
	}
	return started, waiting
}

func queueInside(t *testing.T, c *Coordinator, id string, seats map[string]int, inside ...string) model.Job {
	t.Helper()
	j := model.Job{ID: id, Command: "x", Isolation: "native", Seats: seats, InsideJobs: inside, State: model.StateQueued, CreatedAt: time.Now(), Needs: model.Needs{Cores: 1, MemMB: 64}}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	return j
}

func overAndGone(t *testing.T, c *Coordinator, id string) {
	t.Helper()
	j, _, _ := c.store.GetJob(id)
	j.State = model.StateDone
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	grants, _ := c.store.SeatGrants()
	for _, g := range grants {
		if g.JobID == id {
			c.settleSeat(g, grantKey(g))
		}
	}
}

func TestInnerJobsTakeTurnsWithTheOuterSeat(t *testing.T) {
	c := seatFleet(t, "unity=1")
	c.goneFn = func(model.SeatGrant) (worker.GoneResult, error) {
		return worker.GoneResult{Gone: true, Known: true}, nil
	}
	one := map[string]int{"unity": 1}
	if _, why := startSeatJob(t, c, "outer"); why != "" {
		t.Fatal(why)
	}
	a, b := queueInside(t, c, "a", one, "outer"), queueInside(t, c, "b", one, "outer")
	stranger := queueInside(t, c, "stranger", one)
	started, waiting := placedInside(t, c, "open", a, b, stranger)
	if !slices.Equal(started, []string{"a"}) || !strings.Contains(waiting["b"], "its turn with the unity seat of job outer") || waiting["stranger"] == "" {
		t.Fatalf("started %v, waiting %v", started, waiting)
	}
	// One deeper borrows from the one around it.
	deeper := queueInside(t, c, "deeper", one, "a", "outer")
	if started, waiting = placedInside(t, c, "open", b, deeper, stranger); !slices.Equal(started, []string{"deeper"}) {
		t.Fatalf("started %v, waiting %v", started, waiting)
	}
	overAndGone(t, c, "deeper")
	// The outer one ends first: the seat stays taken for the inner one.
	j, _, _ := c.store.GetJob("outer")
	j.State = model.StateDone
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	c.settleSeats()
	held, _ := c.SeatHolders()
	if len(held) != 2 || !strings.Contains(held[0].Waiting+held[1].Waiting, "job a runs under it") {
		t.Fatalf("held %+v", held)
	}
	if err := c.FreeSeat("outer", "a test"); err == nil {
		t.Error("the seat was freed under a running job")
	}
	if started, _ = placedInside(t, c, "open", b, stranger); len(started) != 0 {
		t.Fatalf("started %v beside the inner job", started)
	}
	overAndGone(t, c, "a")
	waitFor(t, "the outer seat is free", 5*time.Second, func() bool { c.settleSeats(); g, _ := c.store.SeatGrants(); return len(g) == 0 })
	if started, _ = placedInside(t, c, "open", b, stranger); len(started) != 1 {
		t.Fatalf("started %v with one seat free", started)
	}
}

func TestAnInnerJobThatCouldOnlyWaitForGoodIsRefused(t *testing.T) {
	one, two := map[string]int{"unity": 1}, map[string]int{"unity": 2}
	for name, tc := range map[string]struct {
		seats   string
		change  func(*Coordinator, *model.Job)
		refused string // "" when it waits or starts
		started bool
	}{
		"elsewhere":                       {seats: "unity=1", change: func(_ *Coordinator, j *model.Job) { j.Needs.Features = []string{"on:home"} }, refused: "job outer, which this one runs in, holds the seat on open, where this one can't run"},
		"elsewhere, another seat is free": {seats: "unity=2", change: func(_ *Coordinator, j *model.Job) { j.Needs.Features = []string{"on:home"} }, started: true},
		"more than the outer one has":     {seats: "unity=2", change: func(_ *Coordinator, j *model.Job) { j.Seats = two }, refused: "holds 1 of the 2 unity seats this one needs"},
		"more, all free":                  {seats: "unity=3", change: func(_ *Coordinator, j *model.Job) { j.Seats = two }, started: true},
		"detached":                        {seats: "unity=1", change: func(_ *Coordinator, j *model.Job) { j.Detached = true; j.Needs.Features = []string{"on:home"} }},
		"its machine drains": {seats: "unity=1", change: func(c *Coordinator, _ *model.Job) {
			m, _, _ := c.store.GetMachine("open")
			m.DrainingSince = time.Now()
			_ = c.store.SetAdmission(m)
		}, refused: "draining"},
		"its machine is offline a moment": {seats: "unity=1", change: func(c *Coordinator, _ *model.Job) {
			m, _, _ := c.store.GetMachine("open")
			m.Online = false
			_ = c.store.UpsertMachine(m)
		}, started: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := seatFleet(t, tc.seats)
			if _, why := startSeatJob(t, c, "outer"); why != "" {
				t.Fatal(why)
			}
			j := queueInside(t, c, "inner", one, "outer")
			tc.change(c, &j)
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			started, waiting := placedInside(t, c, "open", j)
			cur, _, _ := c.store.GetJob(j.ID)
			if len(started) == 1 != tc.started {
				t.Errorf("started %v, waiting %v", started, waiting)
			}
			if tc.refused == "" {
				if cur.State.Terminal() {
					t.Errorf("%s: %s", cur.State, cur.Reason)
				}
				return
			}
			if cur.ExitCode != 75 || !cur.Withdrawn || !strings.Contains(cur.Reason, "job outer") || !strings.Contains(cur.Reason, tc.refused) {
				t.Errorf("%s, exit %d: %s", cur.State, cur.ExitCode, cur.Reason)
			}
		})
	}
}

// Three jobs in a ring, each with the seat the next one's inner job needs.
func TestOneOfARingIsRefused(t *testing.T) {
	c := seatFleet(t, "a=1,b=1,c=1")
	var inner []model.Job
	for i, name := range []string{"a", "b", "c"} {
		j := queueInside(t, c, "holds-"+name, map[string]int{name: 1})
		if started, waiting := placedInside(t, c, "open", j); len(started) != 1 {
			t.Fatal(waiting)
		}
		inner = append(inner, model.Job{ID: "wants-" + name, Seats: map[string]int{name: 1}, InsideJobs: []string{"holds-" + []string{"b", "c", "a"}[i]}})
	}
	for i, j := range inner {
		inner[i] = queueInside(t, c, j.ID, j.Seats, j.InsideJobs...)
		started, _ := placedInside(t, c, "open", inner...)
		if len(started) != 0 {
			t.Fatalf("started %v", started)
		}
		refused := 0
		for _, k := range inner[:i+1] {
			if cur, _, _ := c.store.GetJob(k.ID); cur.State.Terminal() {
				refused++
			}
		}
		if want := map[bool]int{true: 1}[i == 2]; refused != want {
			t.Fatalf("with %d waiting %d are refused, want %d", i+1, refused, want)
		}
	}
}

func TestNoRoomBesideTheOuterJobNeedsAPerson(t *testing.T) {
	c := seatFleet(t, "unity=1")
	outer, why := startSeatJob(t, c, "outer")
	if why != "" {
		t.Fatal(why)
	}
	j := queueInside(t, c, "inner", map[string]int{"unity": 1}, "outer")
	machines, _ := c.store.ListMachines()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waitForSeatsLocked([]model.Job{j}, machines, nil)
	other := model.Job{ID: "other", Machine: "open"}
	if c.noteStuckInsideLocked([]model.Job{j}, []model.Job{outer, other}); c.stuckInside["inner"] {
		t.Error("another job there ends and makes room")
	}
	if c.noteStuckInsideLocked([]model.Job{j}, []model.Job{outer}); !c.stuckInside["inner"] {
		t.Error("only the outer job is there, and it waits")
	}
}
