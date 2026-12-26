package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// On a Mac whose Docker VM's jobs are measured, a container job starts by
// what the jobs there really use, not by what they reserved.
func TestMeasuredDockerVMStartsByRealUse(t *testing.T) {
	now := time.Now()
	mac := model.Machine{Name: "mac", OS: "darwin", Online: true, Cores: 10, MemTotalMB: 16384, MemAvailMB: 6000,
		Features: []string{"darwin", "linux"}, Docker: &model.DockerEngine{Platform: "linux/arm64", CPUs: 6, MemMB: 8192},
		JobsMemMB: map[string]int{"a": 900, "b": 1100}}
	job := func(id string) model.Job {
		return model.Job{ID: id, State: model.StateRunning, Machine: "mac", StartedAt: now.Add(-10 * time.Minute),
			Container: &model.Container{Source: "Dockerfile"}, Needs: model.Needs{Cores: 2, MemMB: 4096}}
	}
	running := []model.Job{job("a"), job("b")}
	next := job("c")
	next.State, next.StartedAt = model.StateQueued, time.Time{}
	n := model.Needs{Cores: 2, MemMB: 4096, TypicalMemMB: 1024}
	if !InDockerVM(mac, next) {
		t.Skip("this fixture isn't a Docker VM job here")
	}
	// By reservations: 8 GB of limits fill the 8 GB VM.
	u := UsageOf([]model.Machine{mac}, running, nil, now)["mac"]
	if r := refuseNow(mac, u, next, n, time.Now()); !strings.Contains(r.State, "Linux VM has") {
		t.Fatalf("by reservations it should wait for the VM, got %+v", r)
	}
	// Measured: the two use 2 GB with their margin, and a third fits.
	mac.VMJobsMeasured = true
	u = UsageOf([]model.Machine{mac}, running, nil, now)["mac"]
	if u.VMCountedMB != 990+1210 || u.CountedMB != 0 {
		t.Fatalf("counted %d in the VM and %d on the host", u.VMCountedMB, u.CountedMB)
	}
	if r := refuseNow(mac, u, next, n, time.Now()); r != (Refusal{}) {
		t.Fatalf("a job the VM has room for waits: %+v", r)
	}
	// And it still waits once the VM's jobs really fill it.
	mac.JobsMemMB = map[string]int{"a": 3000, "b": 3200}
	u = UsageOf([]model.Machine{mac}, running, nil, now)["mac"]
	if r := refuseNow(mac, u, next, n, time.Now()); !strings.Contains(r.State, "of the memory for jobs free") {
		t.Fatalf("a full VM took a job: %+v", r)
	}
}
