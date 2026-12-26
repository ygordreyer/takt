package worker

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// One bad moment doesn't make a machine overloaded, nor one good one end it.
func TestCPUShareSettles(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	var w cpuWatch
	check := func(share int, ours, want bool) {
		t.Helper()
		w.begin(now, true, nil)
		w.end(now.Add(20*time.Millisecond), nil)
		w.spin(now.Add(20 * time.Millisecond))
		now = now.Add(time.Second)
		w.spun(now, share, ours, nil)
		if c := w.reading(now); c.Overloaded != want || c.SharePct == nil {
			t.Fatalf("after %d%%: %+v, want overloaded %v", share, c, want)
		}
		now = now.Add(cpuCheckEvery)
	}
	check(100, false, false)
	check(10, false, false)
	check(100, false, false)
	check(100, false, false)
	check(10, false, false)
	check(12, false, true)
	check(100, false, true) // the middle one is 12
	check(50, false, true)  // neither little nor plenty: it stays
	check(100, false, false)

	// What Takt's own jobs use up isn't overload, and leaves nothing
	// behind when they end.
	for range 6 {
		check(5, true, false)
	}
	check(100, false, false)
	// Other work beside them that leaves them little is.
	check(5, false, false)
	check(5, false, true)
}

func TestCPUShareOfAStarvedWorker(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	var w cpuWatch
	w.begin(now, true, nil)
	w.end(now, nil)
	w.spin(now)
	if c := w.reading(now.Add(2 * time.Second)); c.Overloaded || c.Waiting || c.SharePct != nil {
		t.Fatalf("while it measures: %+v", c)
	}
	if c := w.reading(now.Add(cpuCheckSlow)); !c.Overloaded || *c.SharePct != 0 {
		t.Fatalf("one that gets nothing: %+v", c)
	}
	w.spun(now, 100, false, nil)
	if c := w.reading(now.Add(2 * cpuCheckEvery)); c.Overloaded || c.Old {
		t.Fatalf("between two checks: %+v", c)
	}
	if c := w.reading(now.Add(cpuCheckOld)); !c.Old {
		t.Fatalf("no check for %s: %+v", cpuCheckOld, c)
	}
	w.begin(now, false, nil)
	if c := w.reading(now); c.SharePct != nil {
		t.Fatalf("what it got in another mode counts: %+v", c)
	}
}

func TestJobsFillCPU(t *testing.T) {
	jobs := func(cores ...float64) model.Machine {
		m := model.Machine{JobsCPUCores: map[string]float64{}}
		for i, c := range cores {
			m.JobsCPUCores[string(rune('a'+i))] = c
		}
		return m
	}
	for i, c := range []struct {
		m          model.Machine
		unmeasured bool
		want       bool
	}{
		{jobs(), false, false},
		{jobs(0.2, 0.3), false, false}, // others leave them little
		{jobs(1.5, 1), false, true},
		{jobs(), true, true},
	} {
		if got := jobsFillCPU(c.m, 4, c.unmeasured); got != c.want {
			t.Errorf("case %d: %v", i, got)
		}
	}
}

func TestKeepBusy(t *testing.T) {
	// Each look at the clock costs 10 ms, of which it gets a share.
	run := func(pct int) (share int, cpu time.Duration) {
		at := time.Unix(0, 0)
		share = keepBusy(func() time.Time {
			at = at.Add(10 * time.Millisecond)
			cpu += 10 * time.Millisecond * time.Duration(pct) / 100
			return at
		}, func() time.Duration { return cpu })
		return share, cpu
	}
	if share, cpu := run(100); share < 99 || cpu > shareQuick+30*time.Millisecond {
		t.Errorf("an idle machine: %d%% after %s", share, cpu)
	}
	if share, cpu := run(20); share < 18 || share > 22 || cpu > 210*time.Millisecond {
		t.Errorf("a fifth: %d%% after %s", share, cpu)
	}
	if share, _ := run(0); share != 0 {
		t.Errorf("nothing: %d%%", share)
	}
}

// The made-up load counts for the worker it names only.
func TestMadeUpLoad(t *testing.T) {
	file := filepath.Join(t.TempDir(), "share")
	if err := os.WriteFile(file, []byte("35\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	real := 77
	for _, c := range []struct {
		setting    string
		share      int
		overloaded bool
	}{
		{"", 77, false},
		{"m2=5", 77, false},
		{"m=5", 77, false},
		{"5", 77, false},
		{"m1=", 77, false},
		{"m1=150", 77, false},
		{"m1=5", 5, true},
		{"m2=5,m1=100", 100, false},
		{"m1=" + file, 35, true},
		{"m1=" + file + "-gone", 77, false},
	} {
		t.Setenv(madeUpLoadEnv, c.setting)
		if got := madeUpLoad("m1", &model.CPUCheck{SharePct: &real}); *got.SharePct != c.share || got.Overloaded != c.overloaded {
			t.Errorf("%q: %d%%, overloaded %v", c.setting, *got.SharePct, got.Overloaded)
		}
	}
	t.Setenv(madeUpLoadEnv, "=5")
	if got := madeUpLoad("", &model.CPUCheck{SharePct: &real}); *got.SharePct != 77 {
		t.Error("a worker without a name took it")
	}
}

func TestKeepBusyForReal(t *testing.T) {
	if n := jobCores(true); n < 1 || n > jobCores(false) {
		t.Errorf("%d cores for jobs in Interactive mode", n)
	}
	if testing.Short() {
		return
	}
	if share := keepBusy(time.Now, cpuTime); share < 0 || share > 100 {
		t.Errorf("%d%%", share)
	}
}
