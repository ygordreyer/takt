package coord

import (
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// A native job stopped by the held memory policy, at its limit or because
// the machine ran out of room, follows its rerun policy.
func TestAHeldMemoryStopFollowsTheRerunPolicy(t *testing.T) {
	reasons := map[string]string{
		"limit": "killed: memory cap 24G reached",
		"room":  "killed: memory cap 8G reached (past its promise, and the machine had no more room)",
	}
	for why, reason := range reasons {
		for _, policy := range []string{model.RerunBeforeStart, model.RerunAlways} {
			c := heldCoordinator(t, MemoryHeld)
			c.revokeFn = func(string, string, int) (worker.RevokeResult, error) {
				return worker.RevokeResult{Known: true, Started: true}, nil
			}
			m := model.Machine{Name: "box", OS: "darwin", Arch: "arm64", Cores: 12, MemTotalMB: 128 * 1024, MemAvailMB: 120 * 1024, Online: true, Features: []string{"darwin", "arm64", "macos-native"}}
			if err := c.store.UpsertMachine(m); err != nil {
				t.Fatal(err)
			}
			j := model.Job{ID: "a", Project: "p", Kind: "k", Command: "x", State: model.StateRunning, Machine: "box", Needs: model.Needs{Features: []string{"darwin", "macos-native"}},
				Rerun: policy, HoldMemMB: 4096, MemLimitMB: 24576, StartedAt: time.Now()}
			if policy == model.RerunBeforeStart {
				j.Launch = &model.Launch{Machine: "box", Acked: true}
			}
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			used := map[string]int{"limit": 24600, "room": 8192}[why]
			c.completeJobExecution(t.Context(), j, m, worker.ExecResult{ExitCode: 137, FailReason: reason, PeakMemMB: used}, 24576, nil)
			got, _, _ := c.store.GetJob("a")
			if policy == model.RerunBeforeStart {
				if got.State != model.StateInterrupted || got.ExitCode != 76 || got.Attempt() != 0 {
					t.Errorf("%s, %s: %s, exit %d, attempt %d (%s)", why, policy, got.State, got.ExitCode, got.Attempt(), got.Reason)
				}
				continue
			}
			q := []model.Job{got}
			promise(c.memoryPolicy(), q, nil)
			if got.State != model.StateQueued || got.Attempt() != 1 || q[0].HoldMemMB <= used {
				t.Errorf("%s, %s: %s, attempt %d, promised %d MB after it used %d", why, policy, got.State, got.Attempt(), q[0].HoldMemMB, used)
			}
		}
	}
}

// A machine with a list whose worker can't check labels gets no job, one
// it would accept included; without a list it takes every job as before.
func TestAnOldWorkerWithAListGetsNoJob(t *testing.T) {
	c := labelFleet(t)
	probed, _, _ := c.store.GetMachine("home")
	probed.ChecksLabels = false // its worker was replaced by an older one
	probed.LastProbeAt = time.Now()
	if err := c.store.UpsertMachine(probed); err != nil {
		t.Fatal(err)
	}
	job := model.Job{Command: "true", Labels: []string{"personal"}, PinMachine: "home"}
	if _, err := c.Submit(job); err != nil {
		t.Fatalf("without a list: %v", err)
	}
	if call := c.jobLabels(probed, job.Labels).call("start"); !slices.Equal(call, []string{"start"}) {
		t.Errorf("an old worker is called with %v", call)
	}
	if err := c.SetAcceptLabels("home", []string{"personal"}, "a test"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(job); err == nil || !strings.Contains(err.Error(), "too old to check") {
		t.Errorf("with a list: %v", err)
	}
	if err := c.admitted(probed, job); err == nil {
		t.Error("a job placed before the list was set went out")
	}
	// The call itself is one an old worker doesn't know, should it have
	// connected since the last look.
	if call := c.jobLabels(probed, job.Labels).call("start"); call[0] == "start" {
		t.Errorf("called with %v", call)
	}
}

func TestAJobInsideAJobGetsItsLabels(t *testing.T) {
	c := labelFleet(t)
	outer, err := c.Submit(model.Job{Command: "outer", Labels: []string{"work"}})
	if err != nil {
		t.Fatal(err)
	}
	inner := model.Job{Command: "inner", Labels: []string{"personal"}, InsideJobs: []string{outer.ID}}
	j, err := c.Submit(inner)
	if err != nil || !slices.Equal(j.Labels, []string{"personal", "work"}) {
		t.Fatalf("labels %v, %v", j.Labels, err)
	}
	deeper, err := c.Submit(model.Job{Command: "deeper", InsideJobs: []string{j.ID}})
	if err != nil || !slices.Equal(deeper.Labels, []string{"personal", "work"}) {
		t.Fatalf("deeper: labels %v, %v", deeper.Labels, err)
	}
	unknown := model.Job{Command: "x", Labels: []string{"personal"}, InsideJobs: []string{"no-such-job"}}
	if _, err := c.Submit(unknown); err != nil {
		t.Errorf("in a fleet without lists: %v", err)
	}
	if err := c.SetAcceptLabels("home", []string{"personal"}, "a test"); err != nil {
		t.Fatal(err)
	}
	unknown.Command = "y"
	if _, err := c.Submit(unknown); err == nil || !strings.Contains(err.Error(), "doesn't know") {
		t.Errorf("inside a job nobody knows: %v", err)
	}
	inner.PinMachine, inner.Command = "home", "z"
	if _, err := c.Submit(inner); err == nil {
		t.Error("a job inside a work job went to a personal machine")
	}
}
