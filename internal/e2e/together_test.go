//go:build !windows

package e2e

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// wrapper is a job wrapper that counts what it starts and gives it a
// session of its own, so nothing of the job shares the runner's group.
func (f *fleet) wrapper() string {
	p := filepath.Join(f.dir, "wrap.sh")
	body := `#!/bin/sh
` + f.hit("wrapped") + ` >/dev/null
exec perl -e 'use POSIX; my $p = fork; if (!$p) { POSIX::setsid(); exec @ARGV; exit 127 } waitpid $p, 0; exit(($? & 127) ? 128 + ($? & 127) : $? >> 8)' -- "$@"
`
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// expectInterrupted waits for a before-start job that was stopped.
func (f *fleet) expectInterrupted(id string) model.Job {
	f.t.Helper()
	j := f.wait(id)
	if j.State != model.StateInterrupted || j.ExitCode != 76 {
		f.t.Errorf("%s ended %s, exit %d (%s)", id, j.State, j.ExitCode, j.Reason)
	}
	return j
}

// untilRunAgain waits for a job's second run, and says what holds it.
func (f *fleet) untilRunAgain(id, name string) {
	f.t.Helper()
	for end := time.Now().Add(90 * time.Second); f.count(name) < 2; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			j := f.job(id)
			f.t.Fatalf("%s didn't run again: %s, promised %d MB, asks %d (%s; %s)", name, j.State, j.HoldMemMB, j.Needs.MemMB, j.Reason, j.WaitReason)
		}
	}
}

// Under the held memory policy a native job may grow past its promise, up
// to its limit. Stopped there, it follows its rerun policy.
func TestTheHeldMemoryLimitFollowsTheRerunPolicy(t *testing.T) {
	// A fleet each: what stopped one job teaches the next its size.
	for _, policy := range []string{model.RerunBeforeStart, model.RerunAlways} {
		t.Run(policy, func(t *testing.T) {
			f := newFleet(t, "m1", "m2")
			f.must(f.takt("fleet", "set", "--memory-policy", "held", "--unknown-mem", "256M", "--native-limit", "512M"))
			id := f.submit(f.hit("held")+`; sleep 2; perl -e '$x = "a" x (900*1024*1024); sleep 30'`, "--rerun", policy, "--name", "held")
			f.until("it started", 60*time.Second, func() bool { return f.count("held") == 1 })
			first := f.job(id).HoldMemMB
			if policy == model.RerunBeforeStart {
				j := f.expectInterrupted(id)
				time.Sleep(1500 * time.Millisecond)
				if n := f.count("held"); n != 1 || !strings.Contains(j.Reason, "memory cap") {
					t.Errorf("ran %d times: %s", n, j.Reason)
				}
				t.Logf("promised %d MB: %s", first, j.Reason)
				return
			}
			f.untilRunAgain(id, "held")
			again := f.job(id).HoldMemMB
			if first <= 0 || again <= first {
				t.Errorf("promised %d MB, then %d", first, again)
			}
			t.Logf("promised %d MB, then %d", first, again)
			_ = f.client.Cancel(context.Background(), id)
		})
	}
}

// The one launch holds however the worker runs and starts its jobs: behind
// a wrapper, from a standalone folder, with ports given out.
func TestOneStartWithAWrapperStandaloneAndPorts(t *testing.T) {
	f := newFleet(t)
	wrap := "TAKT_JOB_WRAPPER=" + f.wrapper()
	f.addWorker(&machine{name: "wrapped", env: []string{wrap, "TAKT_NO_SELF_UPDATE=1"}})
	f.addWorker(&machine{name: "alone", env: []string{wrap}, standalone: filepath.Join(f.dir, "folder")})
	l, err := net.Listen("tcp4", "127.0.0.1:0") // the port the jobs want is taken
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)

	run := func(at, name, policy, cmd string) (string, model.Job) {
		t.Helper()
		before := f.count("wrapped")
		flags := []string{"--rerun", policy, "--name", name, "--forward", port}
		if at != "" {
			flags = append(flags, "--machine", at)
		}
		id := f.submit("test -n \"$PORT\" && test \"$PORT\" != "+port+" && "+f.hit(name)+"; "+cmd, flags...)
		f.until(name+" started", 60*time.Second, func() bool { return f.count(name) > 0 })
		if f.count("wrapped") == before {
			t.Errorf("%s didn't start through the wrapper", name)
		}
		return id, f.job(id)
	}
	for _, at := range []string{"wrapped", "alone"} {
		m := f.machines[at]
		killRunner := func(j model.Job) { _ = syscall.Kill(m.runnerPID(j.ID, j.Attempt()), syscall.SIGKILL) }

		id, j := run(at, at+"-runner", "before-start", "sleep 12")
		killRunner(j)
		f.expectInterrupted(id)

		id, _ = run(at, at+"-offline", "before-start", "sleep 12")
		kill(m.cmd)
		f.expectInterrupted(id)
		f.startWorker(at)

		id, j = run(at, at+"-twice", "before-start", "sleep 4")
		dir := filepath.Join(m.jobsDir(), fmt.Sprintf("%s-r%d", j.ID, j.Attempt()))
		c := exec.Command(taktBin, "worker", "run-detached", dir)
		c.Env = f.env(at, m.env...)
		if err := c.Run(); err == nil {
			t.Error("a second runner of the same attempt ran")
		}
		if end := f.wait(id); end.State != model.StateDone {
			t.Errorf("%s ended %s (%s)", end.ID, end.State, end.Reason)
		}

		time.Sleep(1500 * time.Millisecond)
		for _, name := range []string{"-runner", "-offline", "-twice"} {
			n := f.count(at + name)
			t.Logf("%s%s: ran %d time(s)", at, name, n)
			if n != 1 {
				t.Errorf("%s%s ran %d times", at, name, n)
			}
		}
	}
	// The fault does start other jobs again, on the other machine.
	id, j := run("", "always", "always", "sleep 12")
	_ = syscall.Kill(f.machines[j.Machine].runnerPID(j.ID, j.Attempt()), syscall.SIGKILL)
	f.untilRunAgain(id, "always")
	_ = f.client.Cancel(context.Background(), id)
	if home, _ := os.ReadDir(f.machines["alone"].jobsDir()); len(home) == 0 {
		t.Error("the standalone worker kept its jobs elsewhere")
	}
}

// A job started through a wrapper keeps its seat after its runner died,
// until its own processes are gone too.
func TestASeatOfAWrappedJob(t *testing.T) {
	f := newFleet(t)
	f.addWorker(&machine{name: "m1", env: []string{"TAKT_JOB_WRAPPER=" + f.wrapper()}})
	f.must(f.takt("fleet", "set", "--seats", "unity=1"))
	seat := func(name string, secs int) string {
		return f.submit("trap '' TERM; "+f.beating(name, secs), "--seat", "unity=1", "--name", name, "--rerun", "before-start")
	}
	first := seat("first", 60)
	f.until("first runs", 60*time.Second, func() bool { return f.ran("first") == 1 })
	time.Sleep(3 * time.Second) // the runner has noted the job's processes
	next := seat("next", 1)
	j := f.job(first)
	_ = syscall.Kill(f.machines["m1"].runnerPID(j.ID, j.Attempt()), syscall.SIGKILL)
	f.expectInterrupted(first)
	if j := f.wait(next); j.State != model.StateDone {
		t.Errorf("next ended %s (%s)", j.State, j.Reason)
	}
	f.noOverlap("the runner of a wrapped job died")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hits["wrapped"] != 2 {
		t.Errorf("%d jobs started through the wrapper", f.hits["wrapped"])
	}
}

// A job started inside a job has that one's labels, whatever the script
// does to its environment.
func TestAJobInsideAJobKeepsItsLabels(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	f.must(f.takt("machine", "set", "m2", "--accept-labels", "personal"))
	out := filepath.Join(f.dir, "inner")
	takt := taktBin + " run --detach -q --cores 1 --isolation native --feature " + hostFeature()
	bare := `env -i PATH="$PATH" HOME="$HOME" `
	script := strings.Join([]string{
		"exec 2>>" + out + ".err",
		takt + " --label personal --name plain -- true >>" + out,
		bare + takt + " --label personal --name cleared -- true >>" + out,
		bare + "sh -c '" + takt + " --label personal --name deeper -- true; true' >>" + out,
		bare + takt + " --name unlabelled -- true >>" + out,
		bare + "TAKT_JOB_ID=another-job " + takt + " --label personal --name lied -- true && " + f.hit("lied"),
		bare + takt + " --label personal --machine m2 --name pinned -- true && " + f.hit("pinned"),
		"true",
	}, "\n")
	outer := f.wait(f.submit(script, "--label", "work", "--name", "outer"))
	raw, _ := os.ReadFile(out)
	errs, _ := os.ReadFile(out + ".err")
	ids := strings.Fields(string(raw))
	if outer.State != model.StateDone || len(ids) != 4 {
		t.Fatalf("outer ended %s (%s) with %v\n%s", outer.State, outer.Reason, ids, errs)
	}
	for _, id := range ids {
		j := f.wait(id)
		t.Logf("%s: labels %v, inside %v, %s on %s", j.Kind, j.Labels, j.InsideJobs, j.State, j.Machine)
		if !slices.Contains(j.Labels, "work") || j.Machine != "m1" || j.State != model.StateDone {
			t.Errorf("%s: labels %v, %s on %q", j.Kind, j.Labels, j.State, j.Machine)
		}
	}
	if f.count("lied") != 0 || f.count("pinned") != 0 {
		t.Error("a job inside got past its labels")
	}
	if !strings.Contains(string(errs), "accepts only jobs labelled personal, and this one is labelled personal, work") {
		t.Errorf("refusals: %s", errs)
	}
	// Outside a job nothing is added, and a job without a label is refused
	// by the machine with a list.
	if _, errOut, code := f.takt("run", "--detach", "--machine", "m2", "--isolation", "native", "--", "true"); code == 0 || !strings.Contains(errOut, "this one has no label") {
		t.Errorf("a job without a label: exit %d, %s", code, errOut)
	}
}

// TAKT_E2E_OLD_TAKT is a takt from before labels. A machine with a list
// whose worker is that one gets no job, also when it had a newer one
// before.
func TestAWorkerTooOldForLabelsGetsNoJob(t *testing.T) {
	old := os.Getenv("TAKT_E2E_OLD_TAKT")
	if old == "" {
		t.Skip("needs TAKT_E2E_OLD_TAKT, a takt from before labels")
	}
	f := newFleet(t, "m1", "m2")
	f.must(f.takt("machine", "set", "m2", "--accept-labels", "personal"))
	if j := f.wait(f.submit("true", "--label", "personal", "--machine", "m2")); j.State != model.StateDone {
		t.Fatalf("with its new takt: %s (%s)", j.State, j.Reason)
	}
	m := f.machines["m2"]
	kill(m.cmd)
	m.bin, m.env = old, []string{"TAKT_NO_SELF_UPDATE=1"}
	jobs := func() (n int) {
		_ = filepath.WalkDir(m.jobsDir(), func(_ string, d fs.DirEntry, _ error) error {
			if d != nil && d.Name() == "req.json" {
				n++
			}
			return nil
		})
		return n
	}
	before := jobs()
	m.cmd = f.workerCmd(m)
	f.start(m.cmd)
	// Jobs for it arrive while it connects.
	var last string
	for range 60 {
		_, last, _ = f.takt("run", "--detach", "-q", "--label", "personal", "--machine", "m2", "--isolation", "native", "--feature", hostFeature(), "--", "true")
		if strings.Contains(last, "too old") {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.Contains(last, "its Takt is too old to check that itself") {
		t.Errorf("a job for it: %s", last)
	}
	f.untilOnline("m2")
	time.Sleep(3 * time.Second)
	for range 10 {
		if j := f.wait(f.submit("true", "--label", "personal", "--no-cache")); j.Machine != "m1" {
			t.Errorf("a job ended %s on %q", j.State, j.Machine)
		}
	}
	if n := jobs(); n != before {
		t.Errorf("%d jobs reached it", n-before)
	}
	t.Logf("%d jobs reached the old worker; refused with: %s", jobs()-before, strings.TrimSpace(last))
}
