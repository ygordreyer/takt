package coord

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

func TestAPermissionIsGivenOrRefusedForGood(t *testing.T) {
	c, j, _ := onceJob(t, "before-start", &model.Launch{Machine: "m1", Acked: true})
	if c.grantStart(j.ID, 0) {
		t.Fatal("a job that asks for nothing was let start")
	}
	for i := range 200 {
		j.Permit, j.Launch = &model.Permit{}, &model.Launch{Machine: "m1", Acked: true}
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
		var given, refused bool
		var both sync.WaitGroup
		both.Go(func() { given = c.grantStart(j.ID, 0) })
		both.Go(func() { cur := j; refused = c.refuseStart(&cur) })
		both.Wait()
		if given == refused {
			t.Fatalf("round %d: given %v, refused %v", i, given, refused)
		}
		if again := c.grantStart(j.ID, 0); again != given {
			t.Fatalf("round %d: asked again it says %v after %v", i, again, given)
		}
		if c.grantStart(j.ID, 1) {
			t.Fatal("another attempt was let start")
		}
	}
}

func TestAFullDiskSendsTheJobElsewhere(t *testing.T) {
	full := &model.VMDisk{Name: "the cache disk", SizeBytes: 100, FreeBytes: 3, At: time.Now()}
	other := &model.VMDisk{Name: "disk", At: time.Now()}
	for _, policy := range []string{model.RerunBeforeStart, model.RerunNever, model.RerunAlways} {
		for name, disk := range map[string]*model.VMDisk{"probed disk": full, "another disk": other} {
			t.Run(policy+"/"+name, func(t *testing.T) {
				c, j, m := onceJob(t, policy, &model.Launch{Machine: "m1", Acked: true})
				log, err := os.CreateTemp(t.TempDir(), "log")
				if err != nil {
					t.Fatal(err)
				}
				defer log.Close()
				c.completeJobExecution(t.Context(), j, m, worker.ExecResult{ExitCode: 1, NoRoom: disk,
					InfraError: worker.LaunchVoid + ": this machine's disk has less than 10% free"}, 0, log)
				cur, _, _ := c.store.GetJob(j.ID)
				if cur.State != model.StateQueued || cur.ExitCode != 0 || cur.Retries != 0 || cur.LaunchUsed() || cur.Attempt() != 1 {
					t.Fatalf("%s, exit %d, %d retries, attempt %d, launch %+v", cur.State, cur.ExitCode, cur.Retries, cur.Attempt(), cur.Launch)
				}
				if !strings.Contains(cur.Reason, "m1 has no room on its disk") {
					t.Errorf("reason %q", cur.Reason)
				}
				stored, _, _ := c.store.GetMachine("m1")
				if stored.DiskFull(10) != (disk == full) || slices.Contains(cur.TriedMachines, "m1") == (disk == full) {
					t.Errorf("full: %v, tried: %v", stored.DiskFull(10), cur.TriedMachines)
				}
			})
		}
	}
}

func TestOnlyAPersonEndsTheWaitForAFullDisk(t *testing.T) {
	now := time.Now()
	m := model.Machine{Name: "m1", OS: "linux", Arch: "amd64", Cores: 8, MemTotalMB: 16384, MemAvailMB: 16384, Online: true,
		Features: []string{"linux", "amd64"}, WorkDisk: &model.VMDisk{SizeBytes: 100, FreeBytes: 3, At: now}}
	j := model.Job{ID: "x", Command: "x", Isolation: "native", Needs: model.Needs{Cores: 1, MemMB: 64}, CreatedAt: now}
	for jobs, person := range map[int]bool{0: true, 1: false} {
		w := waitWordsFor(j, []model.MachineStatus{{Machine: m}}, map[string]sched.Usage{"m1": {Jobs: jobs}}, "", nil, false, now)
		if w.person != person {
			t.Errorf("with %d jobs there: person %v (%+v)", jobs, w.person, w)
		}
	}
}

func TestAMissingProgramSendsTheJobElsewhere(t *testing.T) {
	c, j, m := onceJob(t, model.RerunNever, &model.Launch{Machine: "m1", Acked: true})
	c.programMissing(j, m, worker.ExecResult{InfraError: worker.LaunchVoid, MissingProgram: "/opt/x/tool"}, io.Discard)
	cur, _, _ := c.store.GetJob(j.ID)
	if cur.State != model.StateQueued || cur.LaunchUsed() || cur.Missing["m1"].Program != "/opt/x/tool" {
		t.Fatalf("%s, launch %+v, missing %+v", cur.State, cur.Launch, cur.Missing)
	}
}

func TestWithdrawSaysWhatItKnows(t *testing.T) {
	acked := &model.Launch{Machine: "m1", Acked: true}
	for name, tc := range map[string]struct {
		state  model.JobState
		launch *model.Launch
		permit *model.Permit
		answer worker.RevokeResult
		err    error
		stop   bool
		want   string
	}{
		"queued":                 {state: model.StateQueued, want: WithdrawnNow},
		"over":                   {state: model.StateDone, want: WithdrawEnded},
		"on a machine":           {state: model.StateRunning, launch: acked, want: WithdrawStarted},
		"stop, not sent":         {state: model.StateRunning, stop: true, want: WithdrawnNow},
		"stop, not permitted":    {state: model.StateRunning, launch: acked, permit: &model.Permit{}, err: errors.New("offline"), stop: true, want: WithdrawnNow},
		"stop, not started":      {state: model.StateRunning, launch: acked, answer: worker.RevokeResult{Known: true}, stop: true, want: WithdrawnNow},
		"stop, started":          {state: model.StateRunning, launch: acked, answer: worker.RevokeResult{Known: true, Started: true}, stop: true, want: WithdrawStarted},
		"stop, no answer":        {state: model.StateRunning, launch: acked, err: errors.New("offline"), stop: true, want: WithdrawUnknown},
		"stop, its records gone": {state: model.StateRunning, launch: acked, stop: true, want: WithdrawUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			c, j, _ := onceJob(t, "before-start", tc.launch)
			c.revokeFn = func(string, string, int) (worker.RevokeResult, error) { return tc.answer, tc.err }
			j.State, j.Permit = tc.state, tc.permit
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			res, err := c.Withdraw(j.ID, "nobody waits for it", tc.stop)
			if err != nil || res.Outcome != tc.want {
				t.Fatalf("%q, %v; want %q", res.Outcome, err, tc.want)
			}
			cur, _, _ := c.store.GetJob(j.ID)
			if tc.want == WithdrawnNow {
				if again, err := c.Withdraw(j.ID, "again", tc.stop); err != nil || again.Outcome != WithdrawnNow {
					t.Errorf("asked again: %q, %v", again.Outcome, err)
				}
				if c.grantStart(j.ID, 0) || cur.State != model.StateCancelled {
					t.Errorf("it is %s and may still start", cur.State)
				}
			}
			if !tc.stop && tc.want == WithdrawStarted && cur.State != model.StateRunning {
				t.Errorf("it is %s", cur.State)
			}
		})
	}
}
