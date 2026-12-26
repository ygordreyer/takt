package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

var overloadNow = time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

func overloadBox(name string, share int) model.Machine {
	m := heldBox("darwin", 48, 40)
	m.Name, m.Cores, m.LastProbeAt = name, 16, overloadNow
	m.Features = []string{"darwin", "macos-native"}
	m.CPUCheck = &model.CPUCheck{TookMS: 20, SharePct: &share, Overloaded: share < 40}
	return m
}

func waiting(id string, d time.Duration) model.Job {
	return model.Job{ID: id, State: model.StateQueued, CreatedAt: overloadNow.Add(-d), Needs: model.Needs{Cores: 1, MemMB: 1024, Features: []string{"darwin"}}}
}

func runs(m, id string, since time.Duration) model.Job {
	return model.Job{ID: id, State: model.StateRunning, Machine: m, StartedAt: overloadNow.Add(-since), Needs: model.Needs{Cores: 1, MemMB: 1024}}
}

func startedOn(snap Snapshot) map[string]string {
	snap.Now = overloadNow
	on := map[string]string{}
	for _, a := range Plan(snap) {
		if a.Kind == ActionStart {
			on[a.JobID] = a.Machine
		}
	}
	return on
}

func TestJobsKeepOffAnOverloadedMachine(t *testing.T) {
	busy, free := overloadBox("busy", 15), overloadBox("free", 100)
	free.MemAvailMB = 12 * 1024 // less room than the other
	free.CPUUsePct = 60
	both := []model.Machine{busy, free}
	for _, waited := range []time.Duration{0, time.Hour} {
		if on := startedOn(Snapshot{Machines: both, Queued: []model.Job{waiting("a", waited), waiting("b", waited), waiting("c", waited)}}); on["a"] != "free" || on["b"] != "free" || on["c"] != "free" {
			t.Errorf("after %s: %v", waited, on)
		}
	}
	// A smaller share of its cores there beats all of them here.
	free.Cores = 3
	big := waiting("big", time.Hour)
	big.Needs.Cores = 4
	if on := startedOn(Snapshot{Machines: []model.Machine{busy, free}, Queued: []model.Job{big}}); on["big"] != "free" {
		t.Errorf("a job of 4 cores: %v", on)
	}
}

func TestOverloadedMachinesTakeWaitingJobsOneAtATime(t *testing.T) {
	worse, better := overloadBox("a-worse", 5), overloadBox("b-better", 30)
	both := []model.Machine{worse, better}
	if on := startedOn(Snapshot{Machines: both, Queued: []model.Job{waiting("a", OverloadWait-time.Second)}}); len(on) != 0 {
		t.Errorf("before its time: %v", on)
	}
	queue := []model.Job{waiting("1", 3*OverloadWait), waiting("2", 2*OverloadWait), waiting("3", OverloadWait)}
	if on := startedOn(Snapshot{Machines: both, Queued: queue}); len(on) != 2 || on["1"] != "b-better" || on["2"] != "a-worse" {
		t.Errorf("three that waited: %v", on)
	}
	for _, c := range []struct {
		since time.Duration
		want  string
	}{{time.Minute, ""}, {OverloadWait, "b-better"}} {
		on := startedOn(Snapshot{Machines: both[1:], Running: []model.Job{runs("b-better", "old", time.Hour), runs("b-better", "last", c.since)}, Queued: queue})
		if on["1"] != c.want || on["2"] != "" {
			t.Errorf("last one started %s ago: %v", c.since, on)
		}
	}
	// One sent to a machine by name goes by the same rule.
	pinned := waiting("p", OverloadWait)
	pinned.PinMachine, pinned.Needs.Features = "a-worse", []string{"darwin", "on:a-worse"}
	worse.Features = append(worse.Features, "on:a-worse")
	if on := startedOn(Snapshot{Machines: []model.Machine{worse, better}, Queued: []model.Job{pinned}}); on["p"] != "a-worse" {
		t.Errorf("a pinned one: %v", on)
	}
}

// The CPU full of other work must not keep a job waiting without end
// either, but Takt's own jobs filling it is what it waits for.
func TestFullCPUDoesntHoldAJobForGood(t *testing.T) {
	m := overloadBox("mac", 20)
	m.CPUUsePct, m.NativeMemMeasured = 100, true
	run := []model.Job{runs("mac", "r", time.Hour)}
	m.JobsMemMB = map[string]int{"r": 512}
	for _, c := range []struct {
		jobs   float64
		waited time.Duration
		want   bool
	}{{0.5, time.Minute, false}, {0.5, OverloadWait, true}, {12, OverloadWait, false}} {
		m.JobsCPUCores = map[string]float64{"r": c.jobs}
		on := startedOn(Snapshot{Machines: []model.Machine{m}, Running: run, Queued: []model.Job{waiting("a", c.waited)}})
		if (on["a"] != "") != c.want {
			t.Errorf("its jobs use %.1f cores, waited %s: %v", c.jobs, c.waited, on)
		}
	}
}

func TestASilentWorkerCountsAsOverloaded(t *testing.T) {
	m := overloadBox("mac", 100)
	if why, _ := Overloaded(m, overloadNow.Add(ProbeOld)); why != "" {
		t.Errorf("silent for %s: %s", ProbeOld, why)
	}
	if why, share := Overloaded(m, overloadNow.Add(time.Minute)); why != "it hasn't said how busy it is for 1m0s" || share != 0 {
		t.Errorf("silent for a minute: %q %d", why, share)
	}
	m.CPUCheck = nil // a worker too old to measure
	if why, _ := Overloaded(m, overloadNow.Add(time.Hour)); why != "" {
		t.Errorf("without a measurement: %s", why)
	}
}

func TestLinuxGoesByItsPressure(t *testing.T) {
	m := overloadBox("box", 1)
	m.OS, m.CPUPSIMeasured = "linux", true
	if why, _ := Overloaded(m, overloadNow.Add(time.Hour)); why != "" {
		t.Error(why)
	}
}

func TestOverloadRefusalSaysWhenItEnds(t *testing.T) {
	m := overloadBox("mac", 18)
	say := func(j model.Job, u Usage) string {
		return Refuse(m, u, j, EffectiveNeeds(j, nil), overloadNow).String()
	}
	if got := say(waiting("a", time.Second), Usage{}); got != "overloaded by other work (a job would get about 18% of a processor); a job that has waited 3 minutes starts there anyway" {
		t.Error(got)
	}
	if got := say(waiting("a", time.Hour), Usage{Jobs: 1, newest: time.Minute}); !strings.HasSuffix(got, "; it takes one waiting job every 3 minutes") {
		t.Error(got)
	}
	if got := say(waiting("a", time.Hour), Usage{}); got != "" {
		t.Error(got)
	}
	// Where not even a tiny process gets through, a job would only be lost.
	m.CPUCheck = &model.CPUCheck{TookMS: 60000, Waiting: true, Slow: true}
	if got := say(waiting("a", time.Hour), Usage{}); !strings.HasPrefix(got, "CPU starved") {
		t.Error(got)
	}
}
