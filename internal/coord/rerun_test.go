package coord

import (
	"errors"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// onceJob stores a running run-once job on m1 whose attempt 0 was granted.
func onceJob(t *testing.T, policy string, launch *model.Launch) (*Coordinator, model.Job, model.Machine) {
	t.Helper()
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.stopFn = func(model.Machine, string) {}
	m := model.Machine{Name: "m1", OS: "linux", Arch: "amd64"}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	j := model.Job{ID: "once", Command: "x", Rerun: policy, State: model.StateRunning, Machine: "m1",
		StartedAt: time.Now(), CreatedAt: time.Now(), Detached: true, Launch: launch}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	return c, j, m
}

func TestRunOnceJobGoesBackOnlyWithProof(t *testing.T) {
	sent := &model.Launch{Machine: "m1"}
	acked := &model.Launch{Machine: "m1", Acked: true}
	for name, tc := range map[string]struct {
		policy string
		launch *model.Launch
		answer worker.RevokeResult
		err    error
		again  bool
	}{
		"never sent":            {policy: "before-start", again: true},
		"never sent, never":     {policy: "never"},
		"taken back":            {policy: "before-start", launch: acked, answer: worker.RevokeResult{Known: true}, again: true},
		"start lost on the way": {policy: "before-start", launch: sent, again: true},
		"started":               {policy: "before-start", launch: acked, answer: worker.RevokeResult{Known: true, Started: true}},
		"records gone":          {policy: "before-start", launch: acked},
		"no answer":             {policy: "before-start", launch: sent, err: errors.New("timeout")},
		"no record possible":    {policy: "before-start", launch: &model.Launch{Machine: "m1", NoProof: true}, answer: worker.RevokeResult{Known: true}},
		"always":                {policy: "always", launch: nil, again: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, j, m := onceJob(t, tc.policy, tc.launch)
			c.revokeFn = func(string, string, int) (worker.RevokeResult, error) { return tc.answer, tc.err }
			if got := c.requeue(j.ID, m, "m1 was stopped", time.Second); got != tc.again {
				t.Fatalf("requeued: %v", got)
			}
			cur, _, _ := c.store.GetJob(j.ID)
			if tc.again {
				if cur.State != model.StateQueued || cur.LaunchUsed() {
					t.Fatalf("%s, launch %+v", cur.State, cur.Launch)
				}
				return
			}
			if cur.State != model.StateInterrupted || cur.ExitCode != 76 || cur.WasteCause != "interrupted" {
				t.Fatalf("%s, exit %d, %s", cur.State, cur.ExitCode, cur.WasteCause)
			}
		})
	}
}

// A path that sent a job back without asking still can't start it again.
func TestNoSecondLaunchPermission(t *testing.T) {
	c, j, m := onceJob(t, "before-start", &model.Launch{Machine: "m1", Acked: true})
	backToQueue(&j)
	j.State, j.Machine = model.StateRunning, "m1"
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	if c.grantLaunch(&j, m, "m1", false) {
		t.Fatal("a second permission was granted")
	}
	if cur, _, _ := c.store.GetJob(j.ID); cur.State != model.StateInterrupted {
		t.Fatalf("it is %s", cur.State)
	}
}

func TestJobsWithOtherPoliciesShareNoRun(t *testing.T) {
	j := model.Job{Command: "x", GitCommit: "c"}
	plain := dedupeKey(j)
	j.Rerun = "always"
	if dedupeKey(j) != plain {
		t.Error("always is another key than none")
	}
	j.Rerun = "before-start"
	if dedupeKey(j) == plain {
		t.Error("before-start shares the run of a job that may repeat it")
	}
}

func TestTheSameSubmitIsOneJob(t *testing.T) {
	c, j, _ := onceJob(t, "", nil)
	if got, again, err := c.alreadySubmitted(model.Job{ID: j.ID, Command: "x"}); err != nil || !again || got.State != model.StateRunning {
		t.Fatalf("%+v %v %v", got, again, err)
	}
	if _, _, err := c.alreadySubmitted(model.Job{ID: j.ID, Command: "y"}); err == nil {
		t.Fatal("another command took the job's name")
	}
	if _, again, err := c.alreadySubmitted(model.Job{ID: "new", Command: "x"}); err != nil || again {
		t.Fatal(again, err)
	}
}

func TestRetryAtCreationPreservesTheStoredRun(t *testing.T) {
	for _, shared := range []bool{false, true} {
		c, j, _ := onceJob(t, "before-start", &model.Launch{Machine: "m1", Acked: true})
		retry := model.Job{ID: j.ID, Command: j.Command}
		if shared {
			retry = renderJob(t.TempDir())
			retry.ID = j.ID
			j.Command = retry.Command
			lead := j
			lead.ID, lead.DedupeKey = "lead", dedupeKey(retry)
			if err := c.store.SaveJob(lead); err != nil {
				t.Fatal(err)
			}
			j.AttachedTo = lead.ID
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
		}
		// Both requests already passed the handler's first lookup.
		got, err := c.Submit(retry)
		stored, _, _ := c.store.GetJob(j.ID)
		if err != nil || !got.LaunchUsed() || !stored.LaunchUsed() || stored.State != model.StateRunning || got.AttachedTo != j.AttachedTo {
			t.Errorf("shared=%v: reply %s, stored %s, launch %v, err %v", shared, got.State, stored.State, stored.Launch, err)
		}
		retry.Command = "another command"
		if _, err := c.Submit(retry); err == nil {
			t.Error("a different command replaced the run")
		}
	}
}
