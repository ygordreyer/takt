package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A machine whose worker measures its jobs: 128 GB, with what the jobs
// use and what is free given per test.
func measuredMachine(availMB, jobsUseMB int, byJob map[string]int) model.Machine {
	return model.Machine{
		Name: "big", OS: "linux", Arch: "amd64", Online: true, Cores: 24,
		MemTotalMB: 128 * 1024, MemAvailMB: availMB,
		MemMeasured: true, JobsUseMB: jobsUseMB, JobsMemMB: byJob,
	}
}

func runningOn(id string, memMB int, age time.Duration, now time.Time) model.Job {
	return model.Job{ID: id, Kind: id, State: model.StateRunning, Machine: "big", StartedAt: now.Add(-age), Needs: model.Needs{Cores: 1, MemMB: memMB}}
}

// Jobs that hold big limits but use little leave room for more: today's
// rule refuses on the limits, the measured one starts the job.
func TestMeasuredRoomStartsAJobTheLimitsWouldRefuse(t *testing.T) {
	now := time.Now()
	var running []model.Job
	byJob := map[string]int{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		running = append(running, runningOn(id, 20*1024, time.Hour, now)) // 120 GB of limits
		byJob[id] = 4 * 1024                                              // 24 GB really used
	}
	m := measuredMachine(96*1024, 24*1024, byJob)
	j := model.Job{ID: "new", Kind: "new", Needs: model.Needs{Cores: 1, MemMB: 16 * 1024}}
	n := EffectiveNeeds(j, nil)

	u := UsageOf([]model.Machine{m}, running, nil, now)["big"]
	if r := refuseNow(m, u, j, n, time.Now()); r != (Refusal{}) {
		t.Fatalf("measured room refused it: %s", r)
	}
	old := m
	old.MemMeasured = false
	uOld := UsageOf([]model.Machine{old}, running, nil, now)["big"]
	if r := refuseNow(old, uOld, j, n, time.Now()); r == (Refusal{}) {
		t.Fatal("the limits were expected to refuse it")
	}
}

// A job running five minutes or more counts at what it uses plus the
// margin; a younger one at its size, and it may still grow.
func TestCountMemByAge(t *testing.T) {
	m := measuredMachine(64*1024, 0, nil)
	n := model.Needs{MemMB: 8192, TypicalMemMB: 2048}
	j := model.Job{ID: "j"}
	if c, s := countMem(m, j, n, 1000, 10*time.Minute); c != 1100 || s != 0 {
		t.Fatalf("an established job counts %d with %d to grow, want 1100 and 0", c, s)
	}
	if c, s := countMem(m, j, n, 1000, time.Minute); c != 2048 || s != 8192-2048 {
		t.Fatalf("a young job counts %d with %d to grow, want 2048 and %d", c, s, 8192-2048)
	}
	if c, s := countMem(m, j, n, 4000, time.Minute); c != 4400 || s != 8192-4400 {
		t.Fatalf("a young job above its ordinary size counts %d with %d to grow", c, s)
	}
	if c, s := countMem(m, j, n, 0, time.Hour); c != 2048 || s != 8192-2048 {
		t.Fatalf("an unmeasured job counts %d with %d to grow, want its ordinary size", c, s)
	}
}

// Room is kept for one surprise, the biggest, not for every job's.
func TestOneCushionForTheBiggestSurprise(t *testing.T) {
	now := time.Now()
	m := measuredMachine(60*1024, 0, nil)
	hist := map[string]model.HistoryStats{}
	var running []model.Job
	for _, id := range []string{"a", "b", "c"} {
		running = append(running, runningOn(id, 0, time.Minute, now))
		hist[id] = model.HistoryStats{Kind: id, SizeRuns: 5, PeakMemMB: 8000, P95MemMB: 8000, P50MemMB: 2000}
	}
	u := UsageOf([]model.Machine{m}, running, hist, now)["big"]
	if u.CountedMB != 3*2000 {
		t.Fatalf("three young jobs count %d, want %d", u.CountedMB, 3*2000)
	}
	worst := EffectiveNeeds(running[0], hist).MemMB
	if u.CushionMB != worst-2000 {
		t.Fatalf("cushion %d, want one job's surprise %d", u.CushionMB, worst-2000)
	}
}

// When the person's own programs take the memory, the budget shrinks and
// the next job waits, saying so.
func TestMeasuredRoomRefusesWhenThePersonUsesTheMemory(t *testing.T) {
	now := time.Now()
	running := []model.Job{runningOn("a", 8192, time.Hour, now)}
	m := measuredMachine(6*1024, 4*1024, map[string]int{"a": 4 * 1024}) // 6 GB free, jobs hold 4
	j := model.Job{ID: "new", Kind: "new", Needs: model.Needs{Cores: 1, MemMB: 8192}}
	u := UsageOf([]model.Machine{m}, running, nil, now)["big"]
	r := refuseNow(m, u, j, EffectiveNeeds(j, nil), time.Now())
	if !r.Busy || !strings.Contains(r.State, "of the memory for jobs free") {
		t.Fatalf("want a wait for the jobs' memory, got %+v", r)
	}
}

// An ordinary run is the median of the job's own runs; with none, or after
// a kill at its cap, it is the whole size.
func TestTypicalFromHistory(t *testing.T) {
	j := model.Job{Kind: "test", Needs: model.Needs{MemMB: 16384}}
	if n := EffectiveNeeds(j, nil); n.TypicalMemMB != n.MemMB {
		t.Fatalf("no history: typical %d, want all %d", n.TypicalMemMB, n.MemMB)
	}
	hist := map[string]model.HistoryStats{"k": {Kind: "test", SizeRuns: 5, PeakMemMB: 6000, P95MemMB: 6000, P50MemMB: 3000}}
	if n := EffectiveNeeds(j, hist); n.TypicalMemMB != 3000 {
		t.Fatalf("typical %d, want the median 3000", n.TypicalMemMB)
	}
	hist["k"] = model.HistoryStats{Kind: "test", SizeRuns: 5, PeakMemMB: 6000, P95MemMB: 6000, P50MemMB: 3000, CapKillMB: 6000}
	if n := EffectiveNeeds(j, hist); n.TypicalMemMB != n.MemMB {
		t.Fatalf("after a cap kill: typical %d, want all %d", n.TypicalMemMB, n.MemMB)
	}
}

// Jobs at the ceiling on what they may use together, and waiting for
// memory there, make the machine short of memory; pressure below the
// ceiling is one job at its own cap and does not.
func TestShortOfMemoryAtTheJobsCeiling(t *testing.T) {
	m := measuredMachine(20*1024, 59*1024, nil)
	m.JobsBudgetMB = 60 * 1024
	m.MemPSIJobs = 40
	if ShortOfMemory(m) == "" {
		t.Fatal("jobs at their ceiling under pressure: want short of memory")
	}
	m.JobsUseMB = 30 * 1024
	if why := ShortOfMemory(m); why != "" {
		t.Fatalf("pressure below the ceiling: want nothing, got %q", why)
	}
}

// A job under a new name, with a big ask, is expected to use what its
// project's similar jobs used, not what it asked.
func TestTypicalFromSimilarJobs(t *testing.T) {
	j := model.Job{Kind: "render shot 9", Project: "film", Family: "render", Needs: model.Needs{MemMB: 16384}}
	hist := map[string]model.HistoryStats{}
	for i, peak := range []int{2000, 2400, 3000, 9000} {
		k := string(rune('a' + i))
		hist[k] = model.HistoryStats{Kind: "render shot " + k, Project: "film", Family: "render", SizeRuns: 1, PeakMemMB: peak, P95MemMB: peak, P50MemMB: peak}
	}
	n := EffectiveNeeds(j, hist)
	if n.MemMB != 16384 {
		t.Fatalf("its limit is %d, want what it asked", n.MemMB)
	}
	if n.TypicalMemMB < 3000 || n.TypicalMemMB > 9000 {
		t.Fatalf("typical %d, want the similar jobs' 75th percentile", n.TypicalMemMB)
	}
}
