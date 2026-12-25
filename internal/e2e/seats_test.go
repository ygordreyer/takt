//go:build !windows

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// beating is a job that says it runs, under its own name, five times a
// second for about secs seconds.
func (f *fleet) beating(name string, secs int) string {
	return fmt.Sprintf("i=0; while [ $i -lt %d ]; do %s >/dev/null; sleep 0.2; i=$((i+1)); done", secs*5, f.hit(name+"-r$$"))
}

// runs lists who beat, in order, each once per stretch: a run that shows up
// twice overlapped another.
func (f *fleet) runs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Compact(slices.Clone(f.order))
}

func (f *fleet) noOverlap(when string) {
	f.t.Helper()
	runs := f.runs()
	seen := map[string]bool{}
	for _, r := range runs {
		if r == "wrapped" {
			continue
		}
		if seen[r] {
			f.t.Fatalf("%s: two runs held the one seat at once: %v", when, runs)
		}
		seen[r] = true
	}
}

func (f *fleet) ran(name string) int {
	n := 0
	for _, r := range f.runs() {
		if strings.HasPrefix(r, name+"-r") {
			n++
		}
	}
	return n
}

func TestOneSeatIsHeldByOneRunAtATime(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	ctx := context.Background()
	f.must(f.takt("fleet", "set", "--seats", "unity=1"))
	seat := func(name, cmd string, flags ...string) string {
		return f.submit(cmd, append([]string{"--seat", "unity=1", "--name", name}, flags...)...)
	}

	// Two machines, room for all of them, and each leaves a daemon behind
	// that has its own session and no parent.
	var ids []string
	for i := range 4 {
		name := fmt.Sprintf("plain%d", i)
		daemon := fmt.Sprintf(`perl -e 'use POSIX; exit if fork; POSIX::setsid(); exit if fork; $u=shift; while(1){system("curl","-fsS","-m","5","-o","/dev/null",$u); select(undef,undef,undef,0.2)}' %s/%s-r$$`, f.counter.URL, name)
		ids = append(ids, seat(name, daemon+"; "+f.beating(name, 1)))
	}
	for _, id := range ids {
		if j := f.wait(id); j.State != model.StateDone {
			t.Errorf("%s ended %s (%s)", id, j.State, j.Reason)
		}
	}
	f.noOverlap("jobs in turn")

	// Its machine drops off, and it goes back to the queue, while its run
	// goes on over there.
	lost := seat("lost", f.beating("lost", 60))
	f.until("lost runs", 60*time.Second, func() bool { return f.ran("lost") == 1 })
	next := seat("next", f.beating("next", 1))
	at := f.job(lost).Machine
	kill(f.machines[at].cmd)
	f.until("lost is queued again", 40*time.Second, func() bool { return f.job(lost).State == model.StateQueued })
	time.Sleep(6 * time.Second)
	if n := f.ran("lost") + f.ran("next"); n != 1 {
		t.Fatalf("the seat of a machine that is away was given away: %v", f.runs())
	}
	out, _, _ := f.takt("fleet")
	if !strings.Contains(out, at+" isn't connected") {
		t.Errorf("takt fleet: %s", out)
	}
	t.Logf("takt fleet while %s is away:\n%s", at, out)

	// The coordinator restarts meanwhile, and still knows.
	kill(f.coord)
	f.startCoordinator()
	time.Sleep(4 * time.Second)
	if n := f.ran("lost") + f.ran("next"); n != 1 {
		t.Fatalf("a new coordinator gave the seat away: %v", f.runs())
	}
	f.startWorker(at)
	f.until("lost runs again", 60*time.Second, func() bool { return f.ran("lost") == 2 })
	f.noOverlap("after the machine came back")

	// Cancelled: the next starts once it is gone.
	if err := f.client.Cancel(ctx, lost); err != nil {
		t.Fatal(err)
	}
	if j := f.wait(next); j.State != model.StateDone {
		t.Errorf("next ended %s (%s)", j.State, j.Reason)
	}
	f.noOverlap("after a cancel")

	// By hand, for a machine that never comes back.
	gone := seat("gone", f.beating("gone", 60), "--rerun", "never")
	f.until("gone runs", 60*time.Second, func() bool { return f.ran("gone") == 1 })
	if _, _, code := f.takt("fleet", "free-seat", gone); code == 0 {
		t.Error("a running job's seat was freed")
	}
	kill(f.machines[f.job(gone).Machine].cmd)
	if j := f.wait(gone); j.State != model.StateInterrupted {
		t.Errorf("gone ended %s (%s)", j.State, j.Reason)
	}
	f.must(f.takt("fleet", "free-seat", gone))
	if j := f.wait(seat("last", "true")); j.State != model.StateDone {
		t.Errorf("last ended %s (%s)", j.State, j.Reason)
	}
	t.Logf("runs in order: %v", f.runs())

	if _, errOut, code := f.takt("run", "--detach", "--seat", "other", "--isolation", "native", "--", "true"); code == 0 || !strings.Contains(errOut, "no other seat") {
		t.Errorf("a seat the fleet doesn't have: exit %d, %s", code, errOut)
	}
}

// A machine crashes with a job that holds the seat, and starts again: once
// its worker is back the seat frees itself.
func TestASeatIsFreeAfterItsMachineRestarted(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	f.must(f.takt("fleet", "set", "--seats", "unity=1"))
	crashed := f.submit(f.beating("crashed", 60), "--seat", "unity=1", "--name", "crashed", "--rerun", "before-start")
	f.until("it runs", 60*time.Second, func() bool { return f.ran("crashed") == 1 })
	m := f.machines[f.job(crashed).Machine]
	dir := filepath.Join(m.jobsDir(), crashed+"-r0")

	// Everything on it ends at once, and nobody writes down how.
	kill(m.cmd)
	pids := []int{m.runnerPID(crashed, 0)}
	for i := 0; i < len(pids); i++ {
		out, _ := exec.Command("pgrep", "-P", strconv.Itoa(pids[i])).Output()
		for _, l := range strings.Fields(string(out)) {
			pid, _ := strconv.Atoi(l)
			pids = append(pids, pid)
		}
	}
	for _, pid := range pids {
		if pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	next := f.submit("true", "--seat", "unity=1", "--name", "next")
	if j := f.wait(crashed); j.State != model.StateInterrupted {
		t.Errorf("it ended %s (%s)", j.State, j.Reason)
	}
	time.Sleep(3 * time.Second)
	if out, _, _ := f.takt("fleet"); !strings.Contains(out, m.name+" isn't connected") || f.job(next).State != model.StateQueued {
		t.Errorf("the seat is free with no proof: %s", out)
	}

	// The machine started anew since.
	raw, err := os.ReadFile(filepath.Join(dir, "tree"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(raw), "\n")
	if err := os.WriteFile(filepath.Join(dir, "tree"), []byte("boot the-one-before\n"+rest), 0o600); err != nil {
		t.Fatal(err)
	}
	f.startWorker(m.name)
	if j := f.wait(next); j.State != model.StateDone {
		t.Errorf("next ended %s (%s)", j.State, j.Reason)
	}
	if n := f.ran("crashed"); n != 1 {
		t.Errorf("the crashed job ran %d times", n)
	}
}
