//go:build !windows

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

const (
	awayLine = "doesn't answer; still waiting"
	goneLine = "stopped waiting (exit 76)"
)

// command runs takt args as someone at caller does, in the background.
func (f *fleet) command(caller, name string, args ...string) *waitingRun {
	f.t.Helper()
	r := &waitingRun{name: name, cmd: exec.Command(taktBin, args...)}
	r.cmd.Dir, r.cmd.Env = f.repo, f.env(caller+"-people")
	r.cmd.Stdout, r.cmd.Stderr = &r.out, &r.err
	if err := r.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { kill(r.cmd) })
	return r
}

// exitBy is r's exit code, or -1 when it still runs at that time.
func (r *waitingRun) exitBy(by time.Time) int {
	t := time.AfterFunc(time.Until(by), func() { _ = r.cmd.Process.Kill() })
	defer t.Stop()
	return r.exit()
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// When the coordinator stays away for longer than the limit, everyone who
// waits for a job ends and says how to ask later, wherever the job is. The
// jobs know nothing of it: each still starts once, and its result is there
// once the coordinator is.
func TestCallersEndWhenTheCoordinatorStaysAway(t *testing.T) {
	const limit = 20 * time.Second
	t.Setenv(offlineEnv, "2m")
	f := newFleet(t, "m1")
	f.envs = []string{"TAKT_COORDINATOR_GONE_AFTER=" + limit.String()}
	f.addCaller("desk")
	s := f.addStarvingMachine("m2")
	middle, end := filepath.Join(f.dir, "middle"), filepath.Join(f.dir, "end")

	var runs, others []*waitingRun
	call := func(name, before string, flags ...string) {
		made := "made-" + name
		runs = append(runs, f.callFrom("desk", name, f.hit(name)+"; "+before+" echo out-"+name+"; echo in-"+name+" > "+made,
			append(flags, "--artifact", made)...))
	}
	call("ends", untilThere(middle)+";", "--machine", "m1", "--rerun", "before-start")
	call("runs", untilThere(end)+";", "--machine", "m1", "--rerun", "never")
	call("runs-always", untilThere(end)+";", "--machine", "m1", "--rerun", "always")
	for _, r := range runs {
		f.until(r.name+" runs", 60*time.Second, func() bool { return f.count(r.name) == 1 })
	}
	call("starting", "", "--machine", "m2", "--rerun", "before-start")
	f.until("starting is on its machine", 60*time.Second, func() bool { return len(s.stopped()) > 0 })
	seat, open := f.shut()
	call("queued", "", "--seat", seat, "--machine", "m1", "--rerun", "before-start")
	f.untilNamed("queued", model.StateQueued, 60*time.Second)
	local := f.startRun("local", "--seat", seat, "--machine", "m1", "--rerun", "before-start")
	f.untilNamed("local", model.StateQueued, 60*time.Second)
	running := f.named("runs").ID
	others = append(others, f.command("desk", "wait", "wait", running), f.command("desk", "follow", "logs", "-f", running),
		f.command("desk", "until", "logs", running, "--until", "never-said"), f.command("desk", "artifacts", "artifacts", running))
	ids := map[string]string{"local": f.named("local").ID}
	for _, r := range runs {
		ids[r.name] = f.named(r.name).ID
	}
	for _, r := range others {
		ids[r.name] = running
	}
	time.Sleep(2 * time.Second)

	kill(f.coord)
	gone := time.Now()
	touch(t, middle)
	for _, r := range append(append([]*waitingRun{local}, runs...), others...) {
		code := r.exitBy(gone.Add(limit + 40*time.Second))
		took := time.Since(gone).Round(time.Second)
		said := r.err.String()
		t.Logf("%s: exit %d within %s:\n%s", r.name, code, took, said)
		if code != model.ExitJobInterrupted || took < limit {
			t.Errorf("%s: exit %d after %s", r.name, code, took)
		}
		if strings.Count(said, awayLine) != 1 || strings.Count(said, goneLine) != 1 || !strings.Contains(said, "takt wait "+ids[r.name]) {
			t.Errorf("%s said: %s", r.name, said)
		}
		if out := r.out.String(); strings.Contains(out, "takt") {
			t.Errorf("%s: output %q", r.name, out)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	f.startCoordinator()
	var later []*waitingRun
	for _, r := range runs {
		later = append(later, f.command("desk", r.name, "wait", ids[r.name]))
	}
	time.Sleep(5 * time.Second)
	s.off()
	s.wake()
	open()
	touch(t, end)
	for _, r := range later {
		code := r.exitBy(time.Now().Add(150 * time.Second))
		t.Logf("takt wait %s later: exit %d: %s", r.name, code, r.out.String())
		if code != 0 || f.count(r.name) != 1 {
			t.Errorf("%s: exit %d, started %d times: %s%s", r.name, code, f.count(r.name), r.out.String(), r.err.String())
		}
		if out := f.outputOf(ids[r.name]); strings.Count(out, "out-"+r.name+"\n") != 1 {
			t.Errorf("%s: output %q", r.name, out)
		}
		if made, err := os.ReadFile(filepath.Join(f.repo, "made-"+r.name)); err != nil || trim(string(made)) != "in-"+r.name {
			t.Errorf("%s: its file has %q, %v", r.name, made, err)
		}
	}
	// The coordinator sees that a caller on its own machine ended.
	if j := f.untilNamed("local", model.StateCancelled, 30*time.Second); f.count("local") != 0 {
		t.Errorf("local: started %d times (%s)", f.count("local"), j.Reason)
	}
}

// One answer starts the time over, and time in which the caller itself
// stood still, as in a computer's sleep, is none of it.
func TestCallersOutlastShortAbsences(t *testing.T) {
	const limit, short = 50 * time.Second, 30 * time.Second
	t.Setenv(offlineEnv, "2m")
	f := newFleet(t, "m1")
	f.envs = []string{"TAKT_COORDINATOR_GONE_AFTER=" + limit.String()}
	f.addCaller("desk")
	end := filepath.Join(f.dir, "end")
	stays := f.callFrom("desk", "stays", f.hit("stays")+"; "+untilThere(end)+"; echo out-stays", "--rerun", "before-start")
	sleeps := f.callFrom("desk", "sleeps", f.hit("sleeps")+"; "+untilThere(end)+"; echo out-sleeps", "--rerun", "before-start")
	for _, r := range []*waitingRun{stays, sleeps} {
		f.until(r.name+" runs", 60*time.Second, func() bool { return f.count(r.name) == 1 })
	}
	follow := f.command("desk", "follow", "logs", "-f", f.named("stays").ID)
	time.Sleep(2 * time.Second)

	for i := range 2 {
		kill(f.coord)
		gone := time.Now()
		if i == 1 {
			// With the coordinator away before, during and after its sleep.
			time.Sleep(10 * time.Second)
			signalRuns(t, syscall.SIGSTOP, sleeps)
		}
		time.Sleep(time.Until(gone.Add(short)))
		f.startCoordinator()
		t.Logf("away for %s", time.Since(gone).Round(time.Second))
		time.Sleep(12 * time.Second)
	}
	time.Sleep(limit - short)
	kill(f.coord)
	signalRuns(t, syscall.SIGCONT, sleeps)
	time.Sleep(15 * time.Second)
	f.startCoordinator()
	time.Sleep(3 * time.Second)
	touch(t, end)
	for _, r := range []*waitingRun{stays, sleeps, follow} {
		code := r.exitBy(time.Now().Add(90 * time.Second))
		t.Logf("%s: exit %d:\n%s", r.name, code, r.err.String())
		if code != 0 || strings.Contains(r.err.String(), goneLine) || strings.Count(r.err.String(), awayLine) > 1 {
			t.Errorf("%s: exit %d: %s", r.name, code, r.err.String())
		}
		if r != follow && f.count(r.name) != 1 {
			t.Errorf("%s started %d times", r.name, f.count(r.name))
		}
	}
	if !strings.Contains(stays.out.String(), "out-stays\n") || !strings.Contains(sleeps.out.String(), "out-sleeps\n") {
		t.Errorf("output %q and %q", stays.out.String(), sleeps.out.String())
	}
}
