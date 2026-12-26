package coord

import (
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// The queue says why a job waits in one sentence about the job; the full
// reason, machine by machine, stays for its details.
func TestWaitShortSaysWhyInOneSentence(t *testing.T) {
	now := time.Now()
	ms := []model.MachineStatus{
		{Machine: model.Machine{Name: "workstation", OS: "linux", Cores: 16, MemTotalMB: 32768, MemAvailMB: 20000, Online: true, Features: []string{"linux"}}},
		{Machine: model.Machine{Name: "server", OS: "linux", Cores: 8, MemTotalMB: 32768, MemAvailMB: 20000, Online: true, Features: []string{"linux", "cuda"}}},
		{Machine: model.Machine{Name: "builder", OS: "linux", Cores: 8, MemTotalMB: 16384, Online: false, Features: []string{"linux"}}},
	}
	usage := map[string]sched.Usage{"workstation": {Cores: 16, Jobs: 2}, "server": {Cores: 8, Jobs: 1}}
	short := func(j model.Job, waking string) string {
		return waitWordsFor(j, ms, usage, waking, nil, false, now).short
	}
	plain := model.Job{ID: "a", Kind: "k", SnapshotRef: "refs/x", Needs: model.Needs{Cores: 4, MemMB: 2048}}
	if got := short(plain, ""); got != "Waits for 4 free cores" {
		t.Errorf("full fleet: %q", got)
	}
	gpu := plain
	gpu.Needs.Features = []string{"cuda"}
	if got := short(gpu, ""); got != "Waits for 4 free cores on server" {
		t.Errorf("cuda: %q", got)
	}
	metal := plain
	metal.Needs.Features = []string{"metal"}
	if got := short(metal, ""); got != "Waits for a machine with metal" {
		t.Errorf("metal: %q", got)
	}
	// Short of memory on both, and asking for a feature both have.
	ms[0].Features = append(ms[0].Features, "browser")
	ms[1].Features = append(ms[1].Features, "browser")
	usage = map[string]sched.Usage{"workstation": {Cores: 2, MemMB: 30000, Jobs: 1}, "server": {Cores: 2, MemMB: 30000, Jobs: 1}}
	big := model.Job{ID: "b", Kind: "k", SnapshotRef: "refs/x", Needs: model.Needs{Cores: 2, MemMB: 9216, Features: []string{"browser"}}}
	if got := short(big, ""); got != "Waits for 9 GB of memory on a machine with browser" {
		t.Errorf("memory and browser: %q", got)
	}
	usage = map[string]sched.Usage{"workstation": {Cores: 16, Jobs: 2}, "server": {Cores: 8, Jobs: 1}}
	pinned := plain
	pinned.Needs.Features = []string{"on:builder"}
	ms[2].Features = append(ms[2].Features, "on:builder")
	if got := short(pinned, ""); got != "Waits for builder to come back online" {
		t.Errorf("pinned to an offline machine: %q", got)
	}
	ms[0].PausedSince, ms[1].PausedSince = now, now
	if got := short(plain, ""); got != "Waits for workstation or server to run jobs again" {
		t.Errorf("stopped: %q", got)
	}
	// The scheduler's own reasons for holding a job.
	for why, want := range map[string]string{
		"waking builder (no awake machine has room)": "Waits for builder to wake",
		"waits up to 5m for server, which has its image ready: building it on workstation would take longer than the job runs": "Waits for server, which has its image ready",
		"going back to the queue: Takt is stopping it on server":                                                               "Going back to the queue",
	} {
		if got := short(plain, why); got != want {
			t.Errorf("held %q: %q, want %q", why, got, want)
		}
	}
	// One machine, each reason it is busy.
	for _, c := range []struct {
		r    sched.Refusal
		want string
	}{
		{sched.Refusal{State: "its Linux VM has 0 of 8 GB memory free", Need: "4 GB", Busy: true}, "Waits for 2 GB in mac's Linux VM"},
		{sched.Refusal{State: "34 GB memory free right now", Need: "32 GB plus 2 GB", Busy: true}, "Waits for 2 GB of memory on mac"},
		{sched.Refusal{State: "asleep since 14:02; Takt wakes it when work needs it", Busy: true}, "Waits for mac to wake"},
		{sched.Refusal{State: "has room; starts in a moment", Busy: true}, "Starts on mac in a moment"},
		{sched.Refusal{State: sched.DiskFullState, Busy: true}, "Waits for disk space on mac"},
		{sched.Refusal{State: sched.OverloadedState + " (a job would get about 18% of a processor)", Need: "a job that has waited 3 minutes starts there anyway", Busy: true}, "Waits for mac, which other work overloads"},
		{sched.Refusal{State: "has 16 GB memory in all", Need: "64 GB"}, "Too big for mac: needs 64 GB"},
	} {
		if got := oneMachineSentence("mac", c.r, plain.Needs); got != c.want {
			t.Errorf("%q: %q, want %q", c.r.State, got, c.want)
		}
	}
	// What a machine lacks, in a word or two, stays for takt status.
	if got := shortState(sched.Refusal{State: "its Linux VM has 0 of 8 GB memory free", Busy: true}); got != "Linux VM full" {
		t.Errorf("Linux VM full: %q", got)
	}
	if got := shortState(sched.Refusal{State: "34 GB memory free right now", Need: "32 GB plus 2 GB", Busy: true}); got != "low on memory" {
		t.Errorf("live memory short: %q", got)
	}
}

// A queued job shows the size it will reserve, which history can make
// bigger than it asked, so its card agrees with its reason.
func TestWaitWordsCarryTheSizeTheJobWillReserve(t *testing.T) {
	ms := []model.MachineStatus{
		{Machine: model.Machine{Name: "workstation", OS: "linux", Cores: 16, MemTotalMB: 65536, MemAvailMB: 60000, Online: true, Features: []string{"linux"}}},
	}
	usage := map[string]sched.Usage{"workstation": {Cores: 16, MemMB: 60000, Jobs: 3}}
	j := model.Job{ID: "a", Kind: "app: system tests", SnapshotRef: "refs/x", Needs: model.Needs{Cores: 4, MemMB: 9216}}
	history := map[string]model.HistoryStats{"app: system tests": {Kind: "app: system tests", Samples: 5, SizeRuns: 5, PassCount: 5, PeakMemMB: 18000, P95MemMB: 18000}}
	w := waitWordsFor(j, ms, usage, "", history, false, time.Now())
	if w.n.MemMB <= j.Needs.MemMB {
		t.Fatalf("reserves %d MB, want more than the 9216 MB asked (it peaked at 18000)", w.n.MemMB)
	}
	if w.n.MemMB != sched.EffectiveNeeds(j, history).MemMB {
		t.Errorf("reserves %d MB, scheduler sizes it %d MB", w.n.MemMB, sched.EffectiveNeeds(j, history).MemMB)
	}
	// A job held for a machine being woken shows the same size.
	held := waitWordsFor(j, ms, usage, "waking workstation (no awake machine has room)", history, false, time.Now())
	if held.n.MemMB != w.n.MemMB {
		t.Errorf("held: reserves %d MB, want %d MB", held.n.MemMB, w.n.MemMB)
	}
}

func TestWaitShortMixedBrowserCapacity(t *testing.T) {
	refusals := []sched.Refusal{
		{State: "CPU 88% busy, 2 cores kept for interactive use", Busy: true},
		{State: "10 GB of 24 GB of the memory for jobs free", Busy: true},
	}
	if got := severalSentence(make([]model.MachineStatus, 2), refusals, model.Needs{MemMB: 9216}, []string{"browser"}); got != "Waits for CPU or RAM" {
		t.Fatal(got)
	}
}
