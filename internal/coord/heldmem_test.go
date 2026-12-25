package coord

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/store"
)

func heldCoordinator(t *testing.T, policy string) *Coordinator {
	t.Helper()
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if policy != "" {
		if _, err := c.SetFleetSettings(memoryChange(MemorySettingsChange{MemoryPolicy: &policy}), "test"); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func memoryChange(ch MemorySettingsChange) FleetSettingsChange {
	return FleetSettingsChange{MemorySettingsChange: ch}
}

func TestMemorySettings(t *testing.T) {
	c := heldCoordinator(t, "")
	if s, err := c.FleetSettings(); err != nil || s.MemoryPolicy != "" || c.memoryPolicy().held() {
		t.Fatalf("a new fleet has %+v, %v", s, err)
	}
	str := func(s string) *string { return &s }
	s, err := c.SetFleetSettings(memoryChange(MemorySettingsChange{MemoryPolicy: str("held"), UnknownMem: str("16G"), LightFamilies: str(" Terraform, npm  run lint,,")}), "test")
	if err != nil || s.MemoryPolicy != "held" || s.UnknownMemMB != 16384 || len(s.LightFamilies) != 2 || s.LightFamilies[1] != "npm run lint" {
		t.Fatalf("set: %+v, %v", s, err)
	}
	if p := c.memoryPolicy(); p.UnknownMemMB != 16384 || p.LightMemMB != DefaultLightMemMB || p.HeavyMemMB != DefaultHeavyMemMB {
		t.Fatalf("the scheduler goes by %+v", p)
	}
	// All or none.
	if _, err := c.SetFleetSettings(memoryChange(MemorySettingsChange{UnknownMem: str("8G"), HeavyMem: str("lots")}), "test"); err == nil {
		t.Fatal("took a size of lots")
	}
	if _, err := c.SetFleetSettings(memoryChange(MemorySettingsChange{MemoryPolicy: str("hold")}), "test"); err == nil {
		t.Fatal("took a policy of hold")
	}
	if s, _ := c.FleetSettings(); s.UnknownMemMB != 16384 || s.MemoryPolicy != "held" {
		t.Fatalf("a refused change left %+v", s)
	}
	if s, err = c.SetFleetSettings(memoryChange(MemorySettingsChange{UnknownMem: str("")}), "test"); err != nil || s.UnknownMemMB != 0 {
		t.Fatalf("an empty one goes back to Takt's own: %+v, %v", s, err)
	}
}

func TestHeldPromisesByFamilyThenHistory(t *testing.T) {
	c := heldCoordinator(t, MemoryHeld)
	if err := c.store.RecordRun(store.Run{Project: "p", Kind: "python3 known.py", Family: "python3 known.py", DurationSec: 60, PeakMemMB: 10240, Outcome: "done", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	history, err := c.store.LoadHistoryStats()
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct {
		cmd, name string
		want      int
	}{
		{"python3 new.py", "", 32 * 1024},
		{"python3 known.py --fast", "", 12800},
		{"pytest tests/test_a.py", "", 4 * 1024},
		{"xcodebuild build", "", 32 * 1024},
		{"python3 known.py", "nightly", 12800}, // named, so sized by its family
	} {
		j := model.Job{Project: "p", Command: w.cmd, Kind: w.name}
		if w.name == "" {
			j.Kind = normalizeKind(w.cmd)
		}
		c.nameHeld(&j, w.name != "")
		if w.name != "" && j.Kind != w.name {
			t.Errorf("%q lost its name to %q", w.cmd, j.Kind)
		}
		q := []model.Job{j}
		if promise(c.memoryPolicy(), q, history); q[0].HoldMemMB != w.want {
			t.Errorf("%q (%s) is promised %d MB, want %d", w.cmd, q[0].Kind, q[0].HoldMemMB, w.want)
		}
		if promise(MemorySettings{}, q, history); q[0].HoldMemMB != 0 {
			t.Errorf("%q keeps a promise under the measured policy", w.cmd)
		}
	}
}

func TestMeasuredPolicyNamesJobsAsEver(t *testing.T) {
	c := heldCoordinator(t, "")
	j := model.Job{Project: "p", Command: "python3 a.py", Kind: "python3", Family: "python3"}
	if c.nameHeld(&j, false); j.Kind != "python3" || j.Family != "python3" {
		t.Fatalf("named %q, %q", j.Kind, j.Family)
	}
}

func TestRunningPromiseOnlyGrows(t *testing.T) {
	c := heldCoordinator(t, MemoryHeld)
	j := model.Job{ID: "a", Project: "p", Command: "python3 a.py", State: model.StateRunning, Machine: "box", HoldMemMB: 4096, StartedAt: time.Now().Add(-time.Hour)}
	old := model.Job{ID: "old", Project: "p", Command: "make", State: model.StateRunning, Machine: "box", ReservedMemMB: 2048, StartedAt: time.Now()}
	for _, w := range []struct{ use, want int }{{100, 4096}, {6000, 6144}, {100, 6144}} {
		ms := []model.Machine{{Name: "box", JobsMemMB: map[string]int{"a": w.use}}}
		running := []model.Job{j, old}
		c.mu.Lock()
		c.keepPromisesLocked(c.memoryPolicy(), ms, running, nil)
		c.mu.Unlock()
		j = running[0]
		if j.HoldMemMB != w.want {
			t.Errorf("using %d MB it is promised %d, want %d", w.use, j.HoldMemMB, w.want)
		}
		if running[1].HoldMemMB != 2048 {
			t.Errorf("a job from before the policy is promised %d MB, want its 2048", running[1].HoldMemMB)
		}
	}
	if got, ok, _ := c.store.GetJob("a"); !ok || got.HoldMemMB != 6144 {
		t.Errorf("stored with %d MB: a restart loses it", got.HoldMemMB)
	}
}

// Stopped because the machine had no room left, far under its own limit:
// it needs more than it used, not more than the limit.
func TestHeldJobStoppedForRoomIsSizedByWhatItUsed(t *testing.T) {
	c := heldCoordinator(t, MemoryHeld)
	m := model.Machine{Name: "box", OS: "darwin", Arch: "arm64", Cores: 12, MemTotalMB: 64 * 1024, MemAvailMB: 60 * 1024, Online: true, Features: []string{"darwin", "arm64", "macos-native"}}
	j := model.Job{ID: "a", Project: "p", Kind: "k", Command: "x", State: model.StateRunning, Machine: "box", Needs: model.Needs{Features: []string{"darwin", "macos-native"}}, HoldMemMB: 4096, MemLimitMB: 24576, StartedAt: time.Now()}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	if got := jobCapMem(j); got != 24576 {
		t.Fatalf("stopped at %d MB, want its limit", got)
	}
	c.handleMemoryCapOOM(j, m, 24576, 8192, "killed: memory cap 8G reached (no more room)", nil)
	got, _, _ := c.store.GetJob("a")
	if got.State != model.StateQueued || got.Needs.MemMB <= 8192 || got.Needs.MemMB >= 24576 || got.HoldMemMB != 0 || got.MemLimitMB != 0 {
		t.Fatalf("state %s, needs %d MB, promise %d, limit %d", got.State, got.Needs.MemMB, got.HoldMemMB, got.MemLimitMB)
	}
	if next := sched.Promise(got, nil, 4096); next < got.Needs.MemMB {
		t.Fatalf("runs again with %d MB", next)
	}
}

func TestSafetyMemIsOnEveryMachineUnderTheHeldPolicy(t *testing.T) {
	c := heldCoordinator(t, "")
	for name, gb := range map[string]int{"large": 48, "small": 8} {
		if err := c.store.UpsertMachine(model.Machine{Name: name, MemTotalMB: gb * 1024}); err != nil {
			t.Fatal(err)
		}
	}
	held, own, six := MemoryHeld, "", "6G"
	for _, w := range []struct {
		change       MemorySettingsChange
		large, small int
	}{
		{MemorySettingsChange{SafetyMem: &six}, 0, 0}, // counts under the held policy only
		{MemorySettingsChange{MemoryPolicy: &held}, 6 * 1024, 4 * 1024},
		{MemorySettingsChange{SafetyMem: &own}, 4 * 1024, 2 * 1024},
	} {
		if _, err := c.SetFleetSettings(memoryChange(w.change), "test"); err != nil {
			t.Fatal(err)
		}
		ms, err := c.store.ListMachines()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ms {
			if want := map[string]int{"large": w.large, "small": w.small}[m.Name]; m.SafetyMemMB != want {
				t.Errorf("%s leaves %d MB free, want %d", m.Name, m.SafetyMemMB, want)
			}
		}
	}
}

// A queued job's guess, and what a wait for the processor or for memory
// reads like.
func TestWaitWordsOfAComputerWithoutRoom(t *testing.T) {
	m := model.Machine{Name: "box", OS: "darwin", Arch: "arm64", Cores: 12, MemTotalMB: 48 * 1024, MemAvailMB: 40 * 1024, Online: true, Features: []string{"darwin", "arm64", "macos-native"}}
	q := []model.Job{{ID: "a", State: model.StateQueued, Command: "./anything-unknown", Needs: model.Needs{Features: []string{"darwin"}}, CreatedAt: time.Now()}}
	s := MemorySettings{MemoryPolicy: MemoryHeld, UnknownMemMB: DefaultUnknownMemMB, LightMemMB: DefaultLightMemMB, HeavyMemMB: DefaultHeavyMemMB}
	promise(s, q, nil)
	if q[0].GuessFloorMB != sched.MinGuessMB {
		t.Fatalf("an unknown command starts with %d MB at least", q[0].GuessFloorMB)
	}
	words := func(m model.Machine) waitWords {
		return waitWordsFor(q[0], []model.MachineStatus{{Machine: m}}, nil, "", nil, false, time.Now())
	}
	starved, short, full := m, m, m
	starved.CPUCheck = &model.CPUCheck{TookMS: 9000, Waiting: true, Slow: true}
	short.MemPressure = "warn"
	full.MemUnusedMB = 5 * 1024
	for want, m := range map[string]model.Machine{"starved": starved, "memory pressure": short, "needs 2 GB": full} {
		if w := words(m); !strings.Contains(w.why, want) {
			t.Errorf("says %q (%q), want %q in it", w.why, w.short, want)
		} else {
			t.Logf("%s | %s", w.why, w.short)
		}
	}
}
