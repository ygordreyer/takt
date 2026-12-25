package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func TestPromise(t *testing.T) {
	hist := func(h model.HistoryStats) map[string]model.HistoryStats {
		h.Project = "p"
		return map[string]model.HistoryStats{"h": h}
	}
	job := model.Job{Project: "p", Kind: "k", Family: "f"}
	asks := job
	asks.Needs.MemMB = 8 * gbMB
	for name, c := range map[string]struct {
		job  model.Job
		hist map[string]model.HistoryStats
		want int
	}{
		"no history":                    {job, nil, 32 * gbMB},
		"its own largest peak and 25%":  {job, hist(model.HistoryStats{Kind: "k", SizeRuns: 1, PeakMemMB: 10 * gbMB, P95MemMB: 9 * gbMB}), 12800},
		"a small peak":                  {job, hist(model.HistoryStats{Kind: "k", SizeRuns: 1, PeakMemMB: 100, P95MemMB: 100}), MinLearnedMemMB},
		"its family's one run":          {job, hist(model.HistoryStats{Kind: "other", Family: "f", SizeRuns: 1, PeakMemMB: 10 * gbMB}), 12800},
		"runs that measured nothing":    {job, hist(model.HistoryStats{Kind: "k", SizeRuns: 3}), 32 * gbMB},
		"a failed run says too little":  {job, hist(model.HistoryStats{Kind: "k", FailedPeakMB: 5 * gbMB}), 32 * gbMB},
		"a failed run that used more":   {job, hist(model.HistoryStats{Kind: "k", FailedPeakMB: 40 * gbMB}), 50 * gbMB},
		"an ask is never made smaller":  {asks, hist(model.HistoryStats{Kind: "k", SizeRuns: 9, PeakMemMB: 500, P95MemMB: 500}), 8 * gbMB},
		"an ask below its measured use": {asks, hist(model.HistoryStats{Kind: "k", SizeRuns: 1, PeakMemMB: 10 * gbMB}), 12800},
	} {
		if got := Promise(c.job, c.hist, 32*gbMB); got != c.want {
			t.Errorf("%s: promised %d MB, want %d", name, got, c.want)
		}
	}
}

func heldBox(os string, totalGB, availGB int) model.Machine {
	return model.Machine{Name: "box", OS: os, Online: true, Cores: 16, MemTotalMB: totalGB * gbMB, MemAvailMB: availGB * gbMB}
}

func TestHeldPromiseOutlivesAQuietPeriod(t *testing.T) {
	now := time.Now()
	m := heldBox("linux", 64, 60)
	m.MemMeasured, m.JobsMemMB, m.JobsUseMB = true, map[string]int{"a": 2 * gbMB}, 2*gbMB
	quiet := model.Job{ID: "a", State: model.StateRunning, Machine: "box", HoldMemMB: 32 * gbMB, StartedAt: now.Add(-3 * time.Hour)}
	u := UsageOf([]model.Machine{m}, []model.Job{quiet}, nil, now)["box"]
	// 60 free, 2 kept, and 30 it may still take.
	if got := heldRoomMB(m, u); got != 28*gbMB {
		t.Fatalf("room %s, want 28 GB", GB(got))
	}
	next := model.Job{ID: "b", State: model.StateQueued, HoldMemMB: 32 * gbMB, CreatedAt: now}
	if r := Refuse(m, u, next, EffectiveNeeds(next, nil), now); !r.Busy || r.String() != "28 GB of 64 GB memory neither used nor promised, needs 32 GB" {
		t.Fatalf("refusal %q", r)
	}
	// Use past the promise counts in full.
	m.JobsMemMB["a"], m.MemAvailMB = 40*gbMB, 22*gbMB
	u = UsageOf([]model.Machine{m}, []model.Job{quiet}, nil, now)["box"]
	if u.MemMB != 40*gbMB || heldRoomMB(m, u) != 20*gbMB {
		t.Fatalf("counts %s, room %s", GB(u.MemMB), GB(heldRoomMB(m, u)))
	}
}

func TestHeldCountsWindowsFreeCommit(t *testing.T) {
	m := heldBox("windows", 128, 67)
	m.CommitAvailMB = 39 * gbMB
	if got := heldRoomMB(m, Usage{}); got != 37*gbMB {
		t.Fatalf("room %s with 39 GB left to commit, want 37 GB", GB(got))
	}
	if got := heldRoomMB(m, Usage{MemMB: 32 * gbMB, openMB: 30 * gbMB, useMB: 2 * gbMB}); got != 7*gbMB {
		t.Fatalf("room %s beside a promise, want 7 GB", GB(got))
	}
}

// On a Mac what is available stays put as jobs grow, since macOS could
// compress what they hold: a job that takes its promise makes no room.
func TestHeldCountsWhatNothingHoldsOnAMac(t *testing.T) {
	now := time.Now()
	m := heldBox("darwin", 48, 27)
	j := model.Job{ID: "a", State: model.StateRunning, Machine: "box", HoldMemMB: 6 * gbMB, StartedAt: now.Add(-time.Hour)}
	room := func(useMB, unusedMB int) int {
		m.JobsMemMB, m.MemUnusedMB = map[string]int{"a": useMB}, unusedMB
		return heldRoomMB(m, UsageOf([]model.Machine{m}, []model.Job{j}, nil, now)["box"])
	}
	flat, grown := room(0, 14*gbMB), room(6*gbMB, 8*gbMB)
	if flat != 6*gbMB || grown != flat {
		t.Fatalf("room %s while it is flat, %s once it took its promise; want 6 GB both times", GB(flat), GB(grown))
	}
}

func TestHeldWaitsForALargerMachineBeforeItSettles(t *testing.T) {
	now := time.Now()
	small, large := heldBox("linux", 16, 14), heldBox("linux", 64, 10)
	small.Name, large.Name = "small", "large"
	ms := []model.Machine{small, large}
	j := model.Job{ID: "a", State: model.StateQueued, HoldMemMB: 32 * gbMB, CreatedAt: now}
	if n, _ := ClampNeeds(ms, nil, j, EffectiveNeeds(j, nil), now); n.MemMB != 32*gbMB {
		t.Fatalf("settled for %s at once", GB(n.MemMB))
	}
	if n, _ := ClampNeeds(ms, nil, j, EffectiveNeeds(j, nil), now.Add(ClampAfter)); n.MemMB != 13*gbMB { // 14 free, less 819 MB kept, in steps of 256

		t.Fatalf("settled for %s", GB(n.MemMB))
	}
	j.Needs.MemMB = 32 * gbMB
	if n, _ := ClampNeeds(ms, nil, j, EffectiveNeeds(j, nil), now.Add(time.Hour)); n.MemMB != 32*gbMB {
		t.Fatalf("what it asked became %s", GB(n.MemMB))
	}
}

func TestNativeLimitIsApartFromThePromise(t *testing.T) {
	win, linux := heldBox("windows", 64, 50), heldBox("linux", 64, 50)
	light := model.Job{HoldMemMB: 4 * gbMB}
	for name, c := range map[string]struct {
		m           model.Machine
		j           model.Job
		promise, at int
	}{
		"a light job may grow":     {win, light, 4 * gbMB, 24 * gbMB},
		"twice a large promise":    {win, model.Job{HoldMemMB: 20 * gbMB}, 20 * gbMB, 40 * gbMB},
		"never past the machine":   {win, model.Job{HoldMemMB: 40 * gbMB}, 40 * gbMB, 62 * gbMB},
		"linux has its own":        {linux, light, 4 * gbMB, 0},
		"not under another policy": {win, model.Job{}, 4 * gbMB, 0},
	} {
		if got := NativeLimitMB(c.m, c.j, c.promise, 0); got != c.at {
			t.Errorf("%s: stopped at %d MB, want %d", name, got, c.at)
		}
	}
}

func TestHeldSaysWhoseRoomItKeeps(t *testing.T) {
	now := time.Now()
	m := heldBox("linux", 64, 60)
	running := model.Job{ID: "r", State: model.StateRunning, Machine: "box", HoldMemMB: 20 * gbMB, StartedAt: now.Add(-time.Hour)}
	old := model.Job{ID: "old", State: model.StateQueued, HoldMemMB: 50 * gbMB, Needs: model.Needs{MemMB: 50 * gbMB}, CreatedAt: now.Add(-2 * HoldAfter)}
	young := model.Job{ID: "young", State: model.StateQueued, HoldMemMB: 10 * gbMB, CreatedAt: now}
	acts := Plan(Snapshot{Now: now, Machines: []model.Machine{m}, Running: []model.Job{running}, Queued: []model.Job{old, young}})
	if len(acts) != 1 || acts[0].Kind != ActionWait || acts[0].JobID != "young" || !strings.Contains(acts[0].Reason, "kept for job old") {
		t.Fatalf("actions %+v", acts)
	}
}
