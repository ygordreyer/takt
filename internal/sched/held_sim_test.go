package sched

import (
	"fmt"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

const gbMB = 1024

// simJob is a job of the simulation and what it really uses, by how long
// it has run.
type simJob struct {
	job     model.Job
	firstMB int // what it is promised with no history
	useMB   func(ran time.Duration) int
	runs    time.Duration
	begun   time.Time
	done    time.Time
}

// fleetSim runs Plan once a second against machines whose free memory is
// what the jobs there leave, as the coordinator does with fresh probes.
type fleetSim struct {
	t        *testing.T
	held     bool
	now      time.Time
	machines []model.Machine
	baseMB   map[string]int // what the system and its person use
	history  map[string]model.HistoryStats
	jobs     []*simJob
	over     []string // each moment the jobs took more than a machine has
	most     map[string]int
}

func newFleetSim(t *testing.T, held bool, sizesGB ...int) *fleetSim {
	s := &fleetSim{t: t, held: held, now: time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC), baseMB: map[string]int{}, history: map[string]model.HistoryStats{}, most: map[string]int{}}
	for _, gb := range sizesGB {
		name := fmt.Sprintf("m%d", gb)
		s.baseMB[name] = max(gb*gbMB/20, 2*gbMB)
		s.machines = append(s.machines, model.Machine{Name: name, OS: "linux", Arch: "amd64", Cores: 32, CPUPSIMeasured: true, Online: true, MemTotalMB: gb * gbMB, MemMeasured: true})
	}
	return s
}

func (s *fleetSim) submit(id, kind string, firstMB int, runs time.Duration, useMB func(time.Duration) int) *simJob {
	j := &simJob{job: model.Job{ID: id, Kind: kind, Project: "p", State: model.StateQueued, CreatedAt: s.now}, firstMB: firstMB, runs: runs, useMB: useMB}
	s.jobs = append(s.jobs, j)
	return j
}

func (s *fleetSim) step() {
	s.now = s.now.Add(time.Second)
	use, byJob := map[string]int{}, map[string]map[string]int{}
	var running, queued []model.Job
	for _, j := range s.jobs {
		if j.job.State == model.StateRunning && s.now.Sub(j.begun) >= j.runs {
			j.job.State, j.done = model.StateDone, s.now
		}
		if j.job.State == model.StateRunning {
			mb := j.useMB(s.now.Sub(j.begun))
			if byJob[j.job.Machine] == nil {
				byJob[j.job.Machine] = map[string]int{}
			}
			byJob[j.job.Machine][j.job.ID] = mb
			use[j.job.Machine] += mb
			running = append(running, j.job)
		}
		if j.job.State == model.StateQueued {
			if j.job.HoldMemMB = 0; s.held {
				j.job.HoldMemMB = Promise(j.job, s.history, j.firstMB)
			}
			queued = append(queued, j.job)
		}
	}
	for i := range s.machines {
		m := &s.machines[i]
		m.JobsMemMB, m.JobsUseMB = byJob[m.Name], use[m.Name]
		m.MemAvailMB = max(m.MemTotalMB-s.baseMB[m.Name]-use[m.Name], 1)
		if s.baseMB[m.Name]+use[m.Name] > m.MemTotalMB {
			s.over = append(s.over, fmt.Sprintf("%s: %s at %s", m.Name, GB(use[m.Name]), s.now.Format("15:04:05")))
		}
		s.most[m.Name] = max(s.most[m.Name], use[m.Name])
	}
	for name, u := range UsageOf(s.machines, running, s.history, s.now) {
		for _, m := range s.machines {
			if s.held && m.Name == name && u.MemMB > heldLimitMB(m) {
				s.t.Fatalf("%s promised %s of %s", name, GB(u.MemMB), GB(m.MemTotalMB))
			}
		}
	}
	snap := Snapshot{Now: s.now, Machines: s.machines, Running: running, Queued: queued, History: s.history}
	if s.held {
		snap.SlotMemMB = 32 * gbMB
	}
	for _, a := range Plan(snap) {
		if a.Kind != ActionStart {
			continue
		}
		for _, j := range s.jobs {
			if j.job.ID == a.JobID {
				j.job.State, j.job.Machine, j.job.StartedAt, j.job.HoldMemMB, j.begun = model.StateRunning, a.Machine, s.now, a.HoldMemMB, s.now
			}
		}
	}
}

// flatThenJump uses 2 GB for flat, and toMB from then on.
func flatThenJump(flat time.Duration, toMB int) func(time.Duration) int {
	return func(ran time.Duration) int {
		if ran < flat {
			return 2 * gbMB
		}
		return toMB
	}
}

// unknownAndSmall sends count unknown jobs that sit at 2 GB for seven minutes and
// then all take 30 GB, with small tests of known size coming beside them
// every five seconds. It returns the unknown and the small ones.
func unknownAndSmall(s *fleetSim, count int) (unknown, small []*simJob) {
	s.history["t"] = model.HistoryStats{Project: "p", Kind: "unit", Samples: 5, SizeRuns: 5, PassCount: 5, PeakMemMB: 700, P95MemMB: 700, P50MemMB: 700, P95AvgCores: 0.5}
	for i := range count {
		unknown = append(unknown, s.submit(fmt.Sprintf("big%d", i), fmt.Sprintf("python3 big%d.py", i), 32*gbMB, 12*time.Minute, flatThenJump(7*time.Minute, 30*gbMB)))
	}
	for sec := range 25 * 60 {
		if sec%5 == 0 && sec < 20*60 {
			small = append(small, s.submit(fmt.Sprintf("small%d", sec), "unit", 4*gbMB, 20*time.Second, func(time.Duration) int { return 700 }))
		}
		s.step()
	}
	return unknown, small
}

func TestHeldFleetNeverOvercommits(t *testing.T) {
	// Ten fit at once; twenty don't, and the last ones wait their turn.
	for _, count := range []int{10, 20} {
		s := newFleetSim(t, true, 48, 16, 127, 96, 63, 191)
		unknown, small := unknownAndSmall(s, count)
		if len(s.over) > 0 {
			t.Fatalf("overcommitted %d times, first %s", len(s.over), s.over[0])
		}
		on := map[string]int{}
		var last time.Duration
		for _, j := range unknown {
			if j.done.IsZero() {
				t.Errorf("%s never ran to its end", j.job.ID)
			}
			on[j.job.Machine]++
			last = max(last, j.begun.Sub(j.job.CreatedAt))
		}
		if on["m16"] > 0 {
			t.Errorf("an unknown job ran on the 16 GB machine beside larger ones")
		}
		if count == 10 && last > time.Second {
			t.Errorf("an unknown job waited %s with room for all of them", last)
		}
		var worst time.Duration
		for _, j := range small {
			if j.begun.IsZero() {
				t.Fatalf("%s never started", j.job.ID)
			}
			worst = max(worst, j.begun.Sub(j.job.CreatedAt))
		}
		if worst > time.Second {
			t.Errorf("a small test waited %s, not the one second to the next plan", worst)
		}
		t.Logf("%d unknown jobs, by machine %v, the last started after %s; longest wait of %d small tests %s; most used (MB) %v", count, on, last, len(small), worst, s.most)
	}
}

// Twenty of them under the measured policy take more than the machines
// have: the simulation can tell.
func TestMeasuredFleetOvercommitsWhenFlatJobsJump(t *testing.T) {
	s := newFleetSim(t, false, 48, 16, 127, 96, 63, 191)
	unknownAndSmall(s, 20)
	if len(s.over) == 0 {
		t.Fatal("the measured policy held: the simulation proves nothing of the held one")
	}
	t.Logf("%d overcommitted machine-seconds, first %s", len(s.over), s.over[0])
}

// Small jobs that keep coming fill a machine; one that needs most of it
// starts once those that ran before its turn end, and the small ones go on
// in what it leaves.
func TestHeldOlderBigJobIsNotStarved(t *testing.T) {
	s := newFleetSim(t, true, 96)
	s.history["t"] = model.HistoryStats{Project: "p", Kind: "unit", Samples: 5, SizeRuns: 5, PassCount: 5, PeakMemMB: 6 * gbMB, P95MemMB: 6 * gbMB, P50MemMB: 6 * gbMB, P95AvgCores: 0.5}
	small := func(sec int) {
		if sec%7 == 0 { // as fast as the machine runs them, 12 at a time
			s.submit(fmt.Sprintf("s%d", sec), "unit", 0, 90*time.Second, func(time.Duration) int { return 6 * gbMB })
		}
	}
	for sec := range 120 {
		small(sec)
		s.step()
	}
	big := s.submit("big", "big", 0, 5*time.Minute, func(time.Duration) int { return 50 * gbMB })
	big.job.Needs.MemMB = 60 * gbMB
	startedAfter := 0
	for sec := 120; sec < 600; sec++ {
		small(sec)
		s.step()
	}
	for _, j := range s.jobs {
		if j != big && !j.begun.IsZero() && !big.begun.IsZero() && j.begun.After(big.begun) && j.begun.Before(big.begun.Add(big.runs)) {
			startedAfter++
		}
	}
	if big.begun.IsZero() {
		t.Fatal("the big job never started")
	}
	if w := big.begun.Sub(big.job.CreatedAt); w > HoldAfter+95*time.Second {
		t.Errorf("the big job waited %s", w)
	}
	if startedAfter == 0 {
		t.Error("no small job ran beside it")
	}
	if len(s.over) > 0 {
		t.Errorf("overcommitted: %s", s.over[0])
	}
	t.Logf("the big job waited %s; %d small ones started beside it", big.begun.Sub(big.job.CreatedAt), startedAfter)
}

// With only small machines, unknown jobs run one at a time on the largest,
// and small ones on the other.
func TestHeldUnknownJobsTakeTurnsOnTheLargestSmallMachine(t *testing.T) {
	s := newFleetSim(t, true, 16, 24)
	var unknown []*simJob
	for i := range 3 {
		unknown = append(unknown, s.submit(fmt.Sprintf("u%d", i), fmt.Sprintf("u%d", i), 32*gbMB, 4*time.Minute, flatThenJump(time.Minute, 18*gbMB)))
	}
	light := s.submit("light", "lint", 4*gbMB, time.Minute, func(time.Duration) int { return 300 })
	for range 15 * 60 {
		s.step()
		n := 0
		for _, j := range unknown {
			if j.job.State == model.StateRunning {
				n++
			}
		}
		if n > 1 {
			t.Fatalf("%d unknown jobs at once", n)
		}
	}
	for _, j := range unknown {
		if j.done.IsZero() || j.job.Machine != "m24" {
			t.Errorf("%s: on %q, done %s", j.job.ID, j.job.Machine, j.done)
		}
	}
	if light.job.Machine != "m16" || light.begun.Sub(light.job.CreatedAt) > time.Second {
		t.Errorf("the light job ran on %q after %s", light.job.Machine, light.begun.Sub(light.job.CreatedAt))
	}
	if len(s.over) > 0 {
		t.Errorf("overcommitted: %s", s.over[0])
	}
}
