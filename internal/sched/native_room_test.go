package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func TestNativeAdmissionUsesMeasuredRoomAndFallsBackForMissingSamples(t *testing.T) {
	now := time.Now()
	for _, host := range []string{"darwin", "windows"} {
		t.Run(host, func(t *testing.T) {
			m := model.Machine{Name: "desk", OS: host, Cores: 16, CPUUsePct: 25,
				MemTotalMB: 16384, MemAvailMB: 13000, NativeMemMeasured: true,
				JobsMemMB: map[string]int{"building": 1000}}
			running := model.Job{ID: "building", Machine: m.Name, State: model.StateRunning,
				Here: host == "darwin", StartedAt: now.Add(-10 * time.Minute),
				Needs: model.Needs{Cores: 4, MemMB: 12000}}
			next := model.Job{Here: running.Here}
			need := model.Needs{Cores: 4, MemMB: 6000}
			usage := func(m model.Machine) Usage {
				return UsageOf([]model.Machine{m}, []model.Job{running}, nil, now)[m.Name]
			}
			if r := refuseNow(m, usage(m), next, need, time.Now()); r != (Refusal{}) {
				t.Fatalf("the observed jobs leave enough room: %+v", r)
			}

			highCPU := m
			highCPU.CPUUsePct = 82
			if r := refuseNow(highCPU, usage(highCPU), next, need, time.Now()); !strings.Contains(r.State, "CPU") {
				t.Fatalf("accepted a job with no measured CPU room: %+v", r)
			}
			noSample := m
			noSample.JobsMemMB = nil
			if r := refuseNow(noSample, usage(noSample), next, need, time.Now()); !strings.Contains(r.State, "unreserved") {
				t.Fatalf("missing memory sample released a reservation: %+v", r)
			}
			usageWithVM := usage(m)
			usageWithVM.Jobs++
			if r := refuseNow(m, usageWithVM, next, need, time.Now()); !strings.Contains(r.State, "unreserved") {
				t.Fatalf("mixed native and VM use did not keep its reservations: %+v", r)
			}
		})
	}
}
