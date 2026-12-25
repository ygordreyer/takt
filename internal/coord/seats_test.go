package coord

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

func seatFleet(t *testing.T, seats string) *Coordinator {
	t.Helper()
	c := labelFleet(t)
	for _, name := range []string{"open", "home"} {
		m, _, _ := c.store.GetMachine(name)
		m.ProvesGone = true
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.SetFleetSettings(FleetSettingsChange{Seats: &seats}, "a test"); err != nil {
		t.Fatal(err)
	}
	return c
}

// startSeatJob saves a queued job and starts it as a tick does.
func startSeatJob(t *testing.T, c *Coordinator, id string) (model.Job, string) {
	t.Helper()
	j := model.Job{ID: id, Command: "x", Seats: map[string]int{"unity": 1}, State: model.StateQueued, CreatedAt: time.Now()}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	j.State, j.Machine, j.StartedAt = model.StateRunning, "open", time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	return j, c.startLocked(j)
}

func TestASeatIsFreeOnlyWithProof(t *testing.T) {
	c := seatFleet(t, "unity=1")
	var answer atomic.Pointer[func() (worker.GoneResult, error)]
	say := func(res worker.GoneResult, err error) {
		f := func() (worker.GoneResult, error) { return res, err }
		answer.Store(&f)
	}
	c.goneFn = func(model.SeatGrant) (worker.GoneResult, error) { return (*answer.Load())() }
	ask := func(want string) {
		t.Helper()
		g, _ := c.store.SeatGrants()
		if len(g) != 1 {
			t.Fatalf("%d grants", len(g))
		}
		c.settleSeat(g[0], worker.AttemptKey(g[0].JobID, g[0].Attempt))
		held, _ := c.SeatHolders()
		if want == "" {
			if len(held) != 0 {
				t.Fatalf("still held: %+v", held)
			}
			return
		}
		if len(held) != 1 || !strings.Contains(held[0].Waiting, want) {
			t.Fatalf("held %+v, want one that waits because %q", held, want)
		}
		if _, why := startSeatJob(t, c, "second"); why == "" {
			t.Fatal("the seat was given twice")
		}
	}

	j, why := startSeatJob(t, c, "first")
	if why != "" {
		t.Fatal(why)
	}
	c.settleSeats() // it runs: nobody asks
	if g, _ := c.store.SeatGrants(); len(g) != 1 {
		t.Fatal("a running job lost its seat")
	}
	if err := c.FreeSeat("first", "a test"); err == nil {
		t.Fatal("a running job's seat was freed by hand")
	}
	if err := c.store.SeatAcked("first", 0); err != nil {
		t.Fatal(err)
	}
	backToQueue(&j) // its machine went away, and it is to run elsewhere
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	say(worker.GoneResult{}, errors.New("timeout"))
	ask("can't say")
	say(worker.GoneResult{Known: true, Left: "2 of its processes"}, nil)
	ask("2 of its processes")
	say(worker.GoneResult{Gone: true}, nil) // it started there, and the records are lost
	ask("no record of it")
	say(worker.GoneResult{Gone: true, Known: true}, nil)
	ask("")
	if _, why := startSeatJob(t, c, "third"); why != "" {
		t.Fatal(why)
	}
}

// The grant and the start are one write, and a restart keeps it.
func TestSeatsOutliveTheCoordinator(t *testing.T) {
	c := seatFleet(t, "unity=1")
	if _, why := startSeatJob(t, c, "first"); why != "" {
		t.Fatal(why)
	}
	c2, err := New(Config{StateDir: c.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if j, _, _ := c2.store.GetJob("first"); j.State != model.StateRunning {
		t.Fatalf("it is %s", j.State)
	}
	if _, why := startSeatJob(t, c2, "second"); why == "" {
		t.Fatal("a new coordinator gave the seat away")
	}
}

func TestSeatsTheFleetDoesNotHave(t *testing.T) {
	c := seatFleet(t, "unity=2")
	for _, seats := range []map[string]int{{"other": 1}, {"unity": 3}, {"unity": 0}} {
		if _, err := c.Submit(model.Job{Command: "x", Seats: seats}); err == nil {
			t.Errorf("%v was taken", seats)
		}
	}
	if _, err := c.Submit(model.Job{Command: "x", Seats: map[string]int{"unity": 2}}); err != nil {
		t.Error(err)
	}
}
