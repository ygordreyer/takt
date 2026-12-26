//go:build !windows

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

func (f *fleet) signalWorker(name string, sig syscall.Signal) {
	f.t.Helper()
	if err := f.machines[name].cmd.Process.Signal(sig); err != nil {
		f.t.Fatal(err)
	}
}

func signalRuns(t *testing.T, sig syscall.Signal, runs ...*waitingRun) {
	t.Helper()
	for _, r := range runs {
		if err := r.cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
}

// A computer that sleeps, or has no network, for three minutes loses
// nothing: its callers get their results as if they had been there, of a
// job that ended meanwhile, of one that started meanwhile, and of one that
// goes on.
func TestACallersComputerThatWasAwayLosesNothing(t *testing.T) {
	const away = 3 * time.Minute
	f := newFleet(t, "m1")
	f.addCaller("desk")
	net := f.addCaller("lap")
	middle, end := filepath.Join(f.dir, "middle"), filepath.Join(f.dir, "end")
	open := func(path string) {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seat, openDoor := f.shut()
	runs := map[string][]*waitingRun{}
	for _, on := range []string{"desk", "lap"} {
		call := func(name, before string, flags ...string) {
			name = on + "-" + name
			made := "made-" + name
			runs[on] = append(runs[on], f.callFrom(on, name, f.hit(name)+"; "+before+" echo out-"+name+"; echo in-"+name+" > "+made,
				append(flags, "--artifact", made)...))
		}
		call("ends", untilThere(middle)+";", "--rerun", "before-start")
		call("goes-on", untilThere(end)+";", "--rerun", "never")
		for _, name := range []string{"ends", "goes-on"} {
			f.until(on+"-"+name+" runs", 60*time.Second, func() bool { return f.count(on+"-"+name) == 1 })
		}
		call("starts", "", "--seat", seat, "--rerun", "before-start")
		call("starts-always", "", "--seat", seat, "--rerun", "always")
		for _, name := range []string{"starts", "starts-always"} {
			f.untilNamed(on+"-"+name, model.StateQueued, 60*time.Second)
		}
	}
	time.Sleep(time.Second)

	gone := time.Now()
	signalRuns(t, syscall.SIGSTOP, runs["desk"]...)
	f.signalWorker("desk", syscall.SIGSTOP)
	net.cut()
	kill(f.machines["lap"].cmd)

	time.Sleep(time.Until(gone.Add(away / 2)))
	for on, rs := range runs {
		for _, r := range rs {
			if j := f.named(r.name); j.State.Terminal() || j.ID == "" {
				t.Errorf("%s: %s ended %s while its computer was away (%s)", on, r.name, j.State, j.Reason)
			}
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	open(middle)
	openDoor()
	for _, on := range []string{"desk", "lap"} {
		for _, name := range []string{"ends", "starts", "starts-always"} {
			f.untilNamed(on+"-"+name, model.StateDone, 60*time.Second)
		}
	}

	time.Sleep(time.Until(gone.Add(away)))
	f.signalWorker("desk", syscall.SIGCONT)
	signalRuns(t, syscall.SIGCONT, runs["desk"]...)
	net.drop()
	net.join()
	f.restartWorker("lap")
	back := time.Now()
	time.AfterFunc(10*time.Second, func() { _ = os.WriteFile(end, nil, 0o600) })
	for _, on := range []string{"desk", "lap"} {
		for _, r := range runs[on] {
			if code := r.exit(); code != 0 || f.count(r.name) != 1 {
				t.Errorf("%s: exit %d, ran %d times: %s", r.name, code, f.count(r.name), r.err.String())
				continue
			}
			if got := r.out.String(); strings.Count(got, "\nout-"+r.name+"\n") != 1 {
				t.Errorf("%s: output %q", r.name, got)
			}
			if made, err := os.ReadFile(filepath.Join(f.repo, "made-"+r.name)); err != nil || trim(string(made)) != "in-"+r.name {
				t.Errorf("%s: its file has %q, %v", r.name, made, err)
			}
		}
	}
	t.Logf("all results in %s after the computers were back", time.Since(back).Round(time.Second))
}

// With a short lease and a short limit: a killed caller whose computer is
// linked, computers that stay away past the limit, and one that comes back
// without its callers.
func TestHowLongACallersComputerMayBeAway(t *testing.T) {
	const short, limit = 12 * time.Second, 45 * time.Second
	t.Setenv(callerLeaseEnv, short.String())
	f := newFleet(t, "m1")
	f.must(f.takt("fleet", "set", "--caller-lease", limit.String()))
	computers := []string{"linked", "returns", "lost"}
	names := []string{"runs", "queued-always", "queued-once"}
	runs := map[string][]*waitingRun{}
	seat, open := f.shut()
	for _, on := range computers {
		f.addCaller(on)
		name := on + "-runs"
		runs[on] = append(runs[on], f.callFrom(on, name, f.hit(name)+"; sleep 300; "+f.hit(name+"-after"), "--rerun", "before-start"))
		f.until(name, 60*time.Second, func() bool { return f.count(name) == 1 })
		for _, policy := range []string{"always", "once"} {
			name, rerun := on+"-queued-"+policy, "always"
			if policy == "once" {
				rerun = "before-start"
			}
			runs[on] = append(runs[on], f.callFrom(on, name, f.hit(name), "--seat", seat, "--rerun", rerun))
			f.untilNamed(name, model.StateQueued, 60*time.Second)
		}
	}
	silent := f.callFrom("lost", "lost-silent", f.hit("lost-silent"), "--seat", seat, "--rerun", "before-start")
	f.untilNamed("lost-silent", model.StateQueued, 60*time.Second)
	time.Sleep(time.Second)

	alive := func(when string, on ...string) {
		t.Helper()
		for _, c := range on {
			for _, n := range names {
				if j := f.named(c + "-" + n); j.State.Terminal() || j.ID == "" {
					t.Errorf("%s: %s-%s ended %s (%s)", when, c, n, j.State, j.Reason)
				}
			}
		}
	}
	ended := func(on, reason string, by time.Time) {
		t.Helper()
		for _, n := range names {
			j := f.untilNamed(on+"-"+n, model.StateCancelled, time.Until(by))
			if j.Reason != reason || j.Withdrawn != (n == "queued-once") {
				t.Errorf("%s-%s: withdrawn %v (%s)", on, n, j.Withdrawn, j.Reason)
			}
		}
	}

	gone := time.Now()
	signalRuns(t, syscall.SIGSTOP, silent)
	for _, on := range computers {
		for _, r := range runs[on] {
			kill(r.cmd)
		}
		if on != "linked" {
			kill(f.machines[on].cmd)
		}
	}
	ended("linked", coord.ReasonCallerGone, gone.Add(short+15*time.Second))
	t.Logf("the killed callers' jobs ended after %s", time.Since(gone).Round(time.Second))
	time.Sleep(time.Until(gone.Add(short + 10*time.Second)))
	alive("both computers away", "returns", "lost")
	f.restartWorker("returns")
	f.untilOnline("returns")
	back := time.Now()
	time.Sleep(short / 2)
	alive("one computer just back", "returns", "lost")
	ended("returns", coord.ReasonCallerGone, back.Add(short+15*time.Second))
	t.Logf("the jobs of the computer that came back alone ended %s after it", time.Since(back).Round(time.Second))
	time.Sleep(time.Until(gone.Add(limit - 5*time.Second)))
	alive("before the limit", "lost")
	ended("lost", coord.ReasonCallerAway, gone.Add(limit+20*time.Second))
	t.Logf("the jobs of the computer that stayed away ended after %s", time.Since(gone).Round(time.Second))

	f.untilNamed("lost-silent", model.StateCancelled, 20*time.Second)
	signalRuns(t, syscall.SIGCONT, silent)
	if code := silent.exit(); code != 75 || !strings.Contains(silent.err.String(), neverWill) {
		t.Errorf("a caller back too late: exit %d: %s", code, silent.err.String())
	}
	open()
	time.Sleep(5 * time.Second)
	for _, on := range computers {
		for _, n := range []string{"runs-after", "queued-always", "queued-once", "silent"} {
			if c := f.count(on + "-" + n); c != 0 {
				t.Errorf("%s-%s ran %d times with nobody waiting", on, n, c)
			}
		}
	}
}
