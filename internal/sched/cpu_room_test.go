package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A machine whose cores are all reserved still takes a job while its
// measured CPU has room: cores are shared by the kernel, not reserved.
func TestCoresFitByMeasuredCPUNotReservations(t *testing.T) {
	m := model.Machine{Name: "big", Cores: 24, CPUUsePct: 40, CPUPSIMeasured: true}
	u := Usage{Cores: 60} // far more reserved than it has
	if !coresFit(m, u, model.Needs{Cores: 4}) {
		t.Fatal("a machine at 40% CPU turned a job away for its reservations")
	}
}

// A busy CPU takes one more job at a time while little work waits for a
// CPU, and none once much does.
func TestABusyCPUTakesJobsOneAtATimeWhilePressureIsLow(t *testing.T) {
	m := model.Machine{Name: "big", Cores: 24, CPUUsePct: 97, CPUPSI: 8, CPUPSIMeasured: true}
	n := model.Needs{Cores: 4}
	if !coresFit(m, Usage{}, n) {
		t.Fatal("a busy CPU with low pressure took no job")
	}
	if coresFit(m, Usage{fresh: 4}, n) {
		t.Fatal("took a second job in the same round")
	}
	if coresFit(m, Usage{settling: 1}, n) {
		t.Fatal("took a job before the last one showed its load")
	}
	m.CPUPSI = MaxCPUPressure + 5
	if coresFit(m, Usage{}, n) {
		t.Fatal("took a job with work already waiting for a CPU")
	}
	r := refuseNow(m, Usage{}, model.Job{ID: "j"}, model.Needs{Cores: 4, MemMB: 1}, time.Now())
	if !strings.Contains(r.State, "waits for a CPU") {
		t.Fatalf("wait reason: %q", r.State)
	}
	// Someone is at the machine: a busy CPU takes nothing more.
	on := true
	m.CPUPSI, m.Interactive = 0, &on
	if InteractiveCores(m) > 0 && coresFit(m, Usage{}, n) {
		t.Fatal("took a job on a busy CPU in Interactive mode")
	}
}

// A machine that doesn't measure CPU pressure goes by reservations, as before.
func TestCoresFitByReservationsWithoutPressure(t *testing.T) {
	m := model.Machine{Name: "mac", Cores: 10}
	if !coresFit(m, Usage{Cores: 6}, model.Needs{Cores: 4}) || coresFit(m, Usage{Cores: 8}, model.Needs{Cores: 4}) {
		t.Fatal("a machine with no CPU pressure reading didn't go by its reservations")
	}
}

func TestUsageCountsJobsStillSettling(t *testing.T) {
	now := time.Now()
	m := model.Machine{Name: "big", Cores: 24}
	job := func(id string, age time.Duration) model.Job {
		return model.Job{ID: id, State: model.StateRunning, Machine: "big", StartedAt: now.Add(-age), Needs: model.Needs{Cores: 2, MemMB: 1024}}
	}
	u := UsageOf([]model.Machine{m}, []model.Job{job("a", 5*time.Second), job("b", time.Minute)}, nil, now)["big"]
	if u.settling != 1 {
		t.Fatalf("settling %d, want 1", u.settling)
	}
}
