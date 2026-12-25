//go:build !windows

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// Every way Takt starts a job again, against a job whose first run had
// started: before-start runs it once and says so, always runs it again.
func TestAJobThatStartedRunsOnce(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	ctx := context.Background()

	faults := []struct {
		name string
		// cmd is what the job does after its counter.
		cmd    string
		flags  []string
		break_ func(j model.Job)
		heal   func(j model.Job)
		// once: Takt doesn't end this run, so it passes under any policy.
		once bool
	}{
		{name: "memory-cap", cmd: `perl -e '$x = "a" x (900*1024*1024); sleep 30'`, flags: []string{"--mem", "256M"}},
		{name: "runner-killed", break_: func(j model.Job) {
			_ = syscall.Kill(f.machines[j.Machine].runnerPID(j.ID, j.Attempt()), syscall.SIGKILL)
		}},
		{name: "jobs-off", break_: func(j model.Job) {
			f.must(f.takt("machine", "set", j.Machine, "--jobs", "off"))
		}, heal: func(j model.Job) { f.must(f.takt("machine", "set", j.Machine, "--jobs", "on")) }},
		{name: "lid-closed", break_: func(j model.Job) { f.workerPost(j.Machine, "/worker/lid", `{"closed":true}`) },
			heal: func(j model.Job) { f.workerPost(j.Machine, "/worker/lid", `{"closed":false}`) }},
		{name: "sleep", break_: func(j model.Job) { f.workerPost(j.Machine, "/worker/sleep", `{"asleep":true}`) },
			heal: func(j model.Job) { f.workerPost(j.Machine, "/worker/sleep", `{"asleep":false}`) }},
		// The run goes on over there while Takt believes it is gone: under
		// always, two copies are alive at once.
		{name: "offline", break_: func(j model.Job) { kill(f.machines[j.Machine].cmd) },
			heal: func(j model.Job) { f.startWorker(j.Machine) }},
		{name: "link-blip", cmd: "sleep 4", once: true, break_: func(j model.Job) {
			kill(f.machines[j.Machine].cmd)
			f.startWorker(j.Machine)
		}},
		{name: "drain", cmd: "sleep 4", once: true, break_: func(j model.Job) { f.must(f.takt("machine", "drain", j.Machine)) },
			heal: func(j model.Job) { f.must(f.takt("machine", "drain", j.Machine, "--cancel")) }},
		{name: "coordinator-restart", cmd: "sleep 4", once: true, break_: func(model.Job) {
			kill(f.coord)
			f.startCoordinator()
			f.untilOnline("m1")
			f.untilOnline("m2")
		}},
		{name: "coordinator-and-runner", break_: func(j model.Job) {
			kill(f.coord)
			_ = syscall.Kill(f.machines[j.Machine].runnerPID(j.ID, j.Attempt()), syscall.SIGKILL)
			f.startCoordinator()
			f.untilOnline("m1")
			f.untilOnline("m2")
		}},
		{name: "second-runner", cmd: "sleep 4", once: true, break_: func(j model.Job) {
			m := f.machines[j.Machine]
			dir := filepath.Join(m.jobsDir(), fmt.Sprintf("%s-r%d", j.ID, j.Attempt()))
			pid := m.runnerPID(j.ID, j.Attempt())
			c := exec.Command(taktBin, "worker", "run-detached", dir)
			c.Env = f.env(j.Machine)
			if err := c.Run(); err == nil {
				t.Error("a second runner of the same attempt ran")
			}
			if now := m.runnerPID(j.ID, j.Attempt()); now != pid {
				t.Errorf("the second runner took over the first one's pid: %d, was %d", now, pid)
			}
		}},
	}
	for _, fault := range faults {
		policies := []string{model.RerunBeforeStart}
		if !fault.once {
			policies = append(policies, model.RerunAlways) // the fault does start jobs again
		}
		if fault.name == "jobs-off" {
			policies = append(policies, model.RerunNever)
		}
		for _, policy := range policies {
			name := fault.name + "-" + policy
			t.Run(name, func(t *testing.T) {
				old := f.t
				f.t = t
				defer func() { f.t = old }()
				cmd := fault.cmd
				if cmd == "" {
					cmd = "sleep 12"
				}
				id := f.submit(f.hit(name)+"; "+cmd, append([]string{"--rerun", policy, "--name", name}, fault.flags...)...)
				f.until("the job started", 40*time.Second, func() bool { return f.count(name) > 0 })
				var j model.Job
				if fault.break_ != nil {
					j = f.job(id)
					fault.break_(j)
				}
				if policy == model.RerunAlways && !fault.once {
					f.until("it ran again", 60*time.Second, func() bool { return f.count(name) > 1 })
					_ = f.client.Cancel(ctx, id)
				} else {
					end := f.wait(id)
					want, exit, outcome := model.StateInterrupted, 76, "interrupted"
					if fault.once {
						want, exit, outcome = model.StateDone, 0, "passed"
					}
					if end.State != want || end.ExitCode != exit {
						t.Errorf("ended %s, exit %d (%s); want %s, exit %d", end.State, end.ExitCode, end.Reason, want, exit)
					}
					out, _, code := f.takt("wait", "--json", id)
					var res struct {
						Outcome string `json:"outcome"`
					}
					if err := json.Unmarshal([]byte(out), &res); err != nil || res.Outcome != outcome || code != exit {
						t.Errorf("takt wait --json: outcome %q, exit %d (%v)", res.Outcome, code, err)
					}
				}
				if fault.heal != nil {
					fault.heal(j)
				}
				if policy != model.RerunAlways {
					// Long enough for a second run to show up, the machine back.
					time.Sleep(1500 * time.Millisecond)
				}
				n := f.count(name)
				t.Logf("%s: ran %d time(s)", name, n)
				if (policy != model.RerunAlways || fault.once) && n != 1 {
					t.Errorf("ran %d times", n)
				}
			})
		}
	}
}

func (f *fleet) must(out, errOut string, code int) {
	f.t.Helper()
	if code != 0 {
		f.t.Fatalf("takt: exit %d: %s%s", code, out, errOut)
	}
}

// An identical job shares the first one's run. When that one is cancelled
// after it started, the second has had its one run too.
func TestAnAttachedJobSharesTheOneRun(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	for policy, want := range map[string]int{model.RerunBeforeStart: 1, model.RerunAlways: 2} {
		name := "shared-" + policy
		cmd := f.hit(name) + "; sleep 6"
		first := f.submit(cmd, "--rerun", policy, "--name", name)
		f.until("it started", 40*time.Second, func() bool { return f.count(name) > 0 })
		second := f.submit(cmd, "--rerun", policy, "--name", name)
		if at := f.job(second).AttachedTo; at != first {
			t.Fatalf("%s: attached to %q, not %q", policy, at, first)
		}
		if err := f.client.Cancel(context.Background(), first); err != nil {
			t.Fatal(err)
		}
		end := f.wait(second)
		time.Sleep(time.Second)
		if n := f.count(name); n != want {
			t.Errorf("%s: ran %d times, want %d", policy, n, want)
		}
		if policy == model.RerunBeforeStart && end.State != model.StateInterrupted {
			t.Errorf("the attached job ended %s (%s)", end.State, end.Reason)
		}
	}
}

// The fleet's default applies to a job that names no policy.
func TestTheFleetsDefaultPolicy(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	f.must(f.takt("fleet", "set", "--rerun-default", "before-start"))
	id := f.submit(f.hit("default")+"; sleep 12", "--name", "default")
	f.until("it started", 40*time.Second, func() bool { return f.count("default") > 0 })
	j := f.job(id)
	if j.Rerun != model.RerunBeforeStart {
		t.Errorf("its policy is %q", j.Rerun)
	}
	f.must(f.takt("machine", "set", j.Machine, "--jobs", "off"))
	if end := f.wait(id); end.State != model.StateInterrupted || f.count("default") != 1 {
		t.Errorf("ended %s after %d runs", end.State, f.count("default"))
	}
}

// Workers, the coordinator and runners die at random moments, starts in
// flight included, while jobs keep coming: none runs twice.
func TestNoFaultRunsAJobTwice(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	seed := time.Now().UnixNano()
	rnd := rand.New(rand.NewSource(seed))
	t.Logf("seed %d", seed)
	const jobs = 40
	ids := map[string]string{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		names := []string{"m1", "m2"}
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Duration(300+rnd.Intn(1200)) * time.Millisecond):
			}
			m := names[rnd.Intn(2)]
			switch rnd.Intn(5) {
			case 0, 1:
				kill(f.machines[m].cmd)
				time.Sleep(time.Duration(rnd.Intn(1500)) * time.Millisecond)
				f.restartWorker(m)
			case 2:
				kill(f.coord)
				time.Sleep(time.Duration(rnd.Intn(800)) * time.Millisecond)
				f.restartCoordinator()
			case 3:
				_, _, _ = f.takt("machine", "set", m, "--jobs", "off")
				time.Sleep(time.Duration(rnd.Intn(500)) * time.Millisecond)
				_, _, _ = f.takt("machine", "set", m, "--jobs", "on")
			case 4:
				pids, _ := filepath.Glob(filepath.Join(f.machines[m].jobsDir(), "*", "pid"))
				if len(pids) > 0 {
					attempt := filepath.Base(filepath.Dir(pids[len(pids)-1]))
					if _, err := os.Stat(filepath.Join(f.machines[m].jobsDir(), attempt, "result.json")); err != nil {
						var id string
						var n int
						if i := len(attempt) - 3; i > 0 {
							id = attempt[:i]
							_, _ = fmt.Sscanf(attempt[i:], "-r%d", &n)
						}
						if pid := f.machines[m].runnerPID(id, n); pid > 1 {
							_ = syscall.Kill(pid, syscall.SIGKILL)
						}
					}
				}
			}
		}
	}()
	for i := range jobs {
		name := fmt.Sprintf("chaos-%d", i)
		args := []string{"run", "--detach", "-q", "--rerun", "before-start", "--cores", "1", "--mem", "128M",
			"--isolation", "native", "--feature", hostFeature(), "--name", name, "--", "sh", "-c", f.hit(name) + "; sleep 1"}
		out, _, code := f.takt(args...)
		if code == 0 {
			ids[name] = trim(out)
		}
	}
	time.Sleep(8 * time.Second)
	close(stop)
	<-done
	for _, m := range []string{"m1", "m2"} {
		f.untilOnline(m)
	}
	ended := map[model.JobState]int{}
	for i := range jobs {
		name := fmt.Sprintf("chaos-%d", i)
		if id := ids[name]; id != "" {
			end := f.wait(id)
			ended[end.State]++
			if end.State == model.StateDone && f.count(name) != 1 {
				t.Errorf("%s passed after %d runs", name, f.count(name))
			}
		}
		if n := f.count(name); n > 1 {
			t.Errorf("%s ran %d times", name, n)
		}
	}
	t.Logf("%d jobs submitted, ended %v", len(ids), ended)
}
