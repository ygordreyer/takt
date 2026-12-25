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
	// 60 free, 4 kept, and 30 it may still take.
	if got := heldRoomMB(m, u); got != 26*gbMB {
		t.Fatalf("room %s, want 26 GB", GB(got))
	}
	next := model.Job{ID: "b", State: model.StateQueued, HoldMemMB: 32 * gbMB, CreatedAt: now}
	if r := Refuse(m, u, next, EffectiveNeeds(next, nil), now); !r.Busy || r.String() != "26 GB of 64 GB memory neither used nor promised, needs 32 GB" {
		t.Fatalf("refusal %q", r)
	}
	// Use past the promise counts in full.
	m.JobsMemMB["a"], m.MemAvailMB = 40*gbMB, 22*gbMB
	u = UsageOf([]model.Machine{m}, []model.Job{quiet}, nil, now)["box"]
	if u.MemMB != 40*gbMB || heldRoomMB(m, u) != 18*gbMB {
		t.Fatalf("counts %s, room %s", GB(u.MemMB), GB(heldRoomMB(m, u)))
	}
}

func TestHeldCountsWindowsFreeCommit(t *testing.T) {
	m := heldBox("windows", 128, 67)
	m.CommitAvailMB = 39 * gbMB
	if got := heldRoomMB(m, Usage{}); got != 35*gbMB {
		t.Fatalf("room %s with 39 GB left to commit, want 35 GB", GB(got))
	}
	if got := heldRoomMB(m, Usage{MemMB: 32 * gbMB, openMB: 30 * gbMB, useMB: 2 * gbMB}); got != 5*gbMB {
		t.Fatalf("room %s beside a promise, want 5 GB", GB(got))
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
	if flat != 4*gbMB || grown != flat {
		t.Fatalf("room %s while it is flat, %s once it took its promise; want 4 GB both times", GB(flat), GB(grown))
	}
}

func TestHeldWaitsForALargerMachineBeforeItSettles(t *testing.T) {
	now := time.Now()
	small, large := heldBox("linux", 16, 14), heldBox("linux", 64, 10)
	small.Name, large.Name = "small", "large"
	ms := []model.Machine{small, large}
	j := model.Job{ID: "a", State: model.StateQueued, HoldMemMB: 32 * gbMB, GuessFloorMB: MinGuessMB, CreatedAt: now} // Linux holds a job at its size, so a guess can't grow
	if n, _ := ClampNeeds(ms, nil, j, EffectiveNeeds(j, nil), now); n.MemMB != 32*gbMB {
		t.Fatalf("settled for %s at once", GB(n.MemMB))
	}
	if n, _ := ClampNeeds(ms, nil, j, EffectiveNeeds(j, nil), now.Add(ClampAfter)); n.MemMB != 10*gbMB { // 14 free, less the 4 GB always left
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
		"never past the machine":   {win, model.Job{HoldMemMB: 40 * gbMB}, 40 * gbMB, 60 * gbMB},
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

// The person's reserve covers what their programs use already.
func TestReserveCoversWhatProgramsUse(t *testing.T) {
	on := true
	for name, c := range map[string]struct {
		totalGB, keepGB, freeMB, commitMB int
		pressure                          string
		want                              int
	}{
		"programs fill the reserve":             {48, 16, 8 * gbMB, 0, "", 4 * gbMB},
		"programs use part of it":               {48, 16, 40 * gbMB, 0, "", 32 * gbMB},
		"hardly anything is free":               {48, 16, 3 * gbMB, 0, "", 0},
		"commit is short, memory isn't":         {128, 30, 64 * gbMB, 33 * gbMB, "", 29 * gbMB},
		"commit is ample":                       {128, 30, 64 * gbMB, 90 * gbMB, "", 60 * gbMB},
		"a small computer":                      {16, 4, 8600, 0, "", 8600 - 4*gbMB},
		"its system says memory is short":       {48, 16, 20 * gbMB, 0, "warn", 0},
		"its system says memory is nearly gone": {48, 16, 20 * gbMB, 0, "critical", 0},
	} {
		m := heldBox("darwin", c.totalGB, c.totalGB)
		m.Interactive, m.InteractiveKeepMemMB = &on, c.keepGB*gbMB
		m.MemUnusedMB, m.CommitAvailMB, m.MemPressure = c.freeMB, c.commitMB, c.pressure
		if got := heldRoomMB(m, Usage{}); got != c.want {
			t.Errorf("%s: room %d MB, want %d", name, got, c.want)
		}
	}
}

func TestMemoryPressureIsSaid(t *testing.T) {
	m := heldBox("darwin", 48, 40)
	m.MemPressure = "warn"
	j := model.Job{ID: "a", State: model.StateQueued, HoldMemMB: gbMB, Here: true}
	if r := Refuse(m, Usage{}, j, EffectiveNeeds(j, nil), time.Now()); !r.Busy || !strings.HasPrefix(r.State, "memory pressure") {
		t.Fatalf("refusal %q", r)
	}
}

// A size that is asked for or known from runs waits for room for all of it.
func TestOnlyAGuessStartsWithLess(t *testing.T) {
	now := time.Now()
	m := heldBox("darwin", 64, 16)
	m.Features = []string{"darwin", "macos-native"}
	known := map[string]model.HistoryStats{"h": {Project: "p", Kind: "k", SizeRuns: 2, PeakMemMB: 20 * gbMB}}
	for name, c := range map[string]struct {
		job  model.Job
		hist map[string]model.HistoryStats
		want int
	}{
		"a guess":             {model.Job{}, nil, 12 * gbMB},
		"asked for":           {model.Job{Needs: model.Needs{MemMB: 32 * gbMB}}, nil, 0},
		"known from its runs": {model.Job{Project: "p", Kind: "k"}, known, 0},
	} {
		j := c.job
		j.ID, j.State, j.CreatedAt = "a", model.StateQueued, now
		j.Needs.Features = []string{"darwin"}
		SetPromise(&j, c.hist, 32*gbMB)
		got := 0
		for _, a := range Plan(Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{j}, History: c.hist}) {
			if a.Kind == ActionStart {
				got = a.HoldMemMB
				if a.GuessMemMB != 32*gbMB {
					t.Errorf("%s: the whole guess is %s", name, GB(a.GuessMemMB))
				}
			}
		}
		if got != c.want {
			t.Errorf("%s: started with %s, want %s", name, GB(got), GB(c.want))
		}
	}
}

func TestStarvedMachineTakesNoJobs(t *testing.T) {
	m := heldBox("darwin", 48, 40)
	m.CPUUsePct = 64
	j := model.Job{ID: "a", State: model.StateQueued, Here: true}
	refuse := func() Refusal { return Refuse(m, Usage{}, j, EffectiveNeeds(j, nil), time.Now()) }
	m.CPUCheck = &model.CPUCheck{TookMS: 20}
	if r := refuse(); r != (Refusal{}) {
		t.Fatalf("a quick one refuses: %s", r)
	}
	m.CPUCheck = &model.CPUCheck{TookMS: 88978, Waiting: true, Slow: true}
	if r := refuse(); !r.Busy || r.State != "CPU starved: a tiny process at its jobs' priority has waited 1m29s for processor time" {
		t.Fatalf("refusal %q", r)
	}
	if awakeAs(m).CPUCheck != nil {
		t.Fatal("a woken machine still counts as starved")
	}
}

// A large computer in use that could give the whole guess on paper doesn't
// keep a guessed job from a small idle one, even just short of 4 GB.
func TestGuessDoesntWaitForAFullLargeComputer(t *testing.T) {
	now, on := time.Now(), true
	box := func(name string, totalGB, keepGB, unusedMB int) model.Machine {
		m := heldBox("darwin", totalGB, totalGB)
		m.Name, m.Interactive, m.InteractiveKeepMemMB, m.MemUnusedMB = name, &on, keepGB*gbMB, unusedMB
		m.Features = []string{"darwin", "macos-native"}
		return m
	}
	for _, firstMB := range []int{32 * gbMB, 4 * gbMB} { // an unknown command, a light family
		for roomMB, want := range map[int]int{4400: 4096, 3990: 3840, 2100: 2048, 2000: 0} {
			j := model.Job{ID: "a", State: model.StateQueued, CreatedAt: now, Needs: model.Needs{Features: []string{"darwin"}}}
			SetPromise(&j, nil, firstMB)
			if firstMB == 32*gbMB && roomMB == 4400 {
				want = 4352
			}
			ms := []model.Machine{box("large", 48, 16, 5*gbMB), box("small", 16, 4, 4*gbMB+roomMB)}
			got := 0
			for _, a := range Plan(Snapshot{Now: now, Machines: ms, Queued: []model.Job{j}, SlotMemMB: 32 * gbMB}) {
				if a.Kind == ActionStart && a.Machine == "small" {
					got = a.HoldMemMB
				}
			}
			if got != want {
				t.Errorf("guess %s, small computer has %d MB: started with %d MB, want %d", GB(firstMB), roomMB, got, want)
			}
		}
	}
}
