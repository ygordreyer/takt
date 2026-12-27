package main

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

type fakeCheckAgain struct {
	asked []string
	now   map[string]model.MachineStatus
}

func (f *fakeCheckAgain) CheckAgain(_ context.Context, name string) (model.MachineStatus, error) {
	f.asked = append(f.asked, name)
	return f.now[name], nil
}

// Right after git and Docker were installed, status said "needs setup ...
// install git" for two minutes while doctor, which has the machine look
// again, said ready. Status has the machines that need a fix look again
// too, and only those.
func TestStatusRechecksMachinesThatNeedSetup(t *testing.T) {
	git := model.ReadyItem{What: "git", Detail: "isn't installed", Fix: "sudo dnf install git", Blocking: true}
	download := model.ReadyItem{What: "macOS image", Detail: "downloading", Blocking: true, Percent: 40}
	st := model.StatusSummary{Machines: []model.MachineStatus{
		{Machine: model.Machine{Name: "fedora", Online: true, Readiness: []model.ReadyItem{git}}},
		{Machine: model.Machine{Name: "mac", Online: true, Readiness: []model.ReadyItem{download}}},
		{Machine: model.Machine{Name: "off", Readiness: []model.ReadyItem{git}}},
		{Machine: model.Machine{Name: "ready", Online: true}},
	}}
	f := &fakeCheckAgain{now: map[string]model.MachineStatus{"fedora": {Machine: model.Machine{Name: "fedora", Online: true}}}}
	recheckSetup(context.Background(), f, &st)
	if len(f.asked) != 1 || f.asked[0] != "fedora" {
		t.Fatalf("asked %v", f.asked)
	}
	var out strings.Builder
	writeMachines(&out, st, false)
	if strings.Count(out.String(), "dnf install git") != 1 { // the offline machine's, not fedora's
		t.Fatalf("still says to install git:\n%s", out.String())
	}
}

// A machine with Run jobs here off is "jobs off" in takt status, the name
// doctor, join-command and the dashboard use, never "stopped".
func TestMachineStateLineJobsOff(t *testing.T) {
	since := time.Now().Add(-time.Hour)
	if got := machineStateLine(model.Machine{Online: true, PausedSince: since}); !strings.HasPrefix(got, "jobs off since ") {
		t.Errorf("online, jobs off: %q", got)
	}
	if got := machineStateLine(model.Machine{OfflineSince: since, PausedSince: since}); !strings.HasSuffix(got, ", jobs off") || strings.Contains(got, "stopped") {
		t.Errorf("offline, jobs off: %q", got)
	}
}

// takt status lists the caller's own jobs before anything else, and other
// people's by name and project, never their command lines.
func TestWriteStatusOwnJobsFirst(t *testing.T) {
	now := time.Now()
	st := model.StatusSummary{
		Machines: []model.MachineStatus{{Machine: model.Machine{Name: "box", OS: "linux", Arch: "amd64", Online: true, Cores: 8}}},
		Running: []model.Job{
			{ID: "mine-1", Kind: "go test", Command: "go test ./...", WorkDir: "/work/app/sub", State: model.StateRunning, Machine: "box", CreatedAt: now},
			{ID: "theirs-1", Kind: "rails test", Command: "bin/rails test SECRET=1", WorkDir: "/work/other", Project: "other", State: model.StateRunning, Machine: "box", Here: true},
		},
		Queued: []model.Job{
			{ID: "theirs-2", Kind: "cargo test", Command: "cargo test --secret", WorkDir: "/work/other", Project: "other", State: model.StateQueued},
		},
		Recent: []model.Job{
			{ID: "mine-0", Kind: "lint", WorkDir: "/work/app", State: model.StateDone, CreatedAt: now.Add(-time.Hour)},
		},
	}
	var b strings.Builder
	writeStatus(&b, st, model.Caller{Dir: "/work/app"}, now, false)
	out := b.String()
	if !strings.HasPrefix(out, "Your jobs (app)") {
		t.Fatalf("the caller's jobs aren't first:\n%s", out)
	}
	if i, j := strings.Index(out, "mine-1"), strings.Index(out, "mine-0"); i < 0 || j < i || j > strings.Index(out, "Machines") {
		t.Errorf("own jobs, running before ended, before the machines:\n%s", out)
	}
	for _, want := range []string{"theirs-1", "other", "rails test", "cargo test"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "SECRET") || strings.Contains(out, "--secret") {
		t.Errorf("shows another's command line:\n%s", out)
	}
	// A --here job runs on the machine that started it, maybe not the one
	// asking: its row names that machine, never "Running here".
	if !strings.Contains(out, "on box") || strings.Contains(out, "Running here") {
		t.Errorf("a --here job's row doesn't name its machine:\n%s", out)
	}

	b.Reset()
	writeStatus(&b, st, model.Caller{Dir: "/work/empty"}, now, false)
	if !strings.HasPrefix(b.String(), "Your jobs (empty): none") {
		t.Errorf("no own jobs:\n%s", b.String())
	}
}

// takt status is a table in GB, with a short reason for each queued job,
// and the whole reason with -v.
func TestWriteStatusTable(t *testing.T) {
	now := time.Now()
	reason := "waking build-box (no awake machine has room; it sleeps until a job needs it)"
	st := model.StatusSummary{
		Machines: []model.MachineStatus{
			{Machine: model.Machine{Name: "build-box", Coordinator: true, OS: "linux", Arch: "amd64", Online: true, Cores: 24, MemTotalMB: 63488,
				Readiness: []model.ReadyItem{{What: "docker", Detail: "the takt account can't use Docker", Fix: "sudo usermod -aG docker takt"}}},
				ReservedCores: 29, ReservedMemMB: 55296, RunningJobs: 3},
			{Machine: model.Machine{Name: "mac-mini", OS: "darwin", Arch: "arm64", Online: true, Cores: 10, MemTotalMB: 16384}, ReservedCores: 2, ReservedMemMB: 6656, RunningJobs: 1},
		},
		Queued: []model.Job{{ID: "q1", Kind: "webapp: full test suite", Project: "webapp", Priority: model.PriorityCheck, State: model.StateQueued, WaitReason: reason}},
	}
	var b strings.Builder
	writeStatus(&b, st, model.Caller{Dir: "/work/app"}, now, false)
	out := b.String()
	for _, want := range []string{
		"NAME", "build-box (coordinator)  ready", "29 of 24 *", "54 of 62 GB", "6.5 of 16 GB",
		"! docker: sudo usermod -aG docker takt", "More cores booked than the machine has",
		"P1  webapp: full test suite  webapp  waking build-box\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "MB") || strings.Contains(out, "cores=") || strings.Contains(out, "jobs queued behind it") {
		t.Errorf("not scannable:\n%s", out)
	}
	b.Reset()
	writeStatus(&b, st, model.Caller{Dir: "/work/app"}, now, true)
	if !strings.Contains(b.String(), reason) || !strings.Contains(b.String(), "q1") {
		t.Errorf("-v lacks the whole reason or the ID:\n%s", b.String())
	}
}

// takt run's first line names the job and how to wait for it.
func TestSubmittedLine(t *testing.T) {
	j := model.Job{ID: "20261203-1", Kind: "go test", State: model.StateQueued}
	if got := submittedLine(j, true); got != "takt: job 20261203-1 queued (go test); waiting here. Elsewhere: takt wait 20261203-1, or takt logs 20261203-1 --until <regex>" {
		t.Errorf("run: %s", got)
	}
	if got := submittedLine(j, false); got != "takt: job 20261203-1 queued (go test); takt wait 20261203-1 for its result, or takt logs 20261203-1 --until <regex>" {
		t.Errorf("detach: %s", got)
	}
}

// A wait for a seat's lock says who has it, whatever else keeps the job.
func TestStatusSaysWhoHasASeatLock(t *testing.T) {
	held := "m2: " + sched.SeatLockedState + " (one: who: a script, purpose: release (nightly))"
	for in, want := range map[string]string{
		"waits for " + held:                         "waits for " + held,
		"m1: 0 of 8 cores free (needs 2) · " + held: held,
		held + " · " + held:                         held + " · " + held,
		"m1: 0 of 8 cores free (needs 2)":           "m1: 0 of 8 cores free",
	} {
		if got := waitWords(in, false); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	if got := waitWords(held+strings.Repeat("x", 500), false); utf8.RuneCountInString(got) > 200 {
		t.Errorf("%d characters", len(got))
	}
}
