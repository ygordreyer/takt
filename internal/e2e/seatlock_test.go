//go:build !windows

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// lockFleet is a fleet with one seat, whose machines have a lock folder
// for it, each in the home folder the test gives its worker.
func lockFleet(t *testing.T, names ...string) *fleet {
	f := newFleet(t, names...)
	f.must(f.takt("fleet", "set", "--seats", "one=1"))
	for _, name := range names {
		f.must(f.takt("machine", "set", name, "--seat-lock", "one="+f.machines[name].lock()))
	}
	return f
}

func (m *machine) lock() string { return filepath.Join(m.home, "turn.lock") }

func (m *machine) holder() string {
	raw, _ := os.ReadFile(filepath.Join(m.lock(), "holder"))
	return string(raw)
}

func (m *machine) locked() bool {
	_, err := os.Lstat(m.lock())
	return err == nil
}

// someoneElse takes m's lock as a program outside Takt does.
func (f *fleet) someoneElse(m *machine) {
	f.t.Helper()
	if err := os.Mkdir(m.lock(), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.lock(), "holder"), []byte("who: a build script\npurpose: release\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fleet) letGo(m *machine) {
	f.t.Helper()
	if err := os.RemoveAll(m.lock()); err != nil {
		f.t.Fatal(err)
	}
}

var oneSeat = []string{"--seat", "one=1"}

func (f *fleet) seated(name, command string, flags ...string) string {
	f.t.Helper()
	return f.submit(command, append([]string{"--name", name, "--seat", "one=1"}, flags...)...)
}

// The setting is a machine's own, off until someone sets it, and outlives
// a restart of the coordinator and of the worker.
func TestSeatLockSetting(t *testing.T) {
	f := newFleet(t, "m1")
	m := f.machines["m1"]
	f.must(f.takt("fleet", "set", "--seats", "one=1"))

	seen := filepath.Join(f.dir, "seen")
	look := fmt.Sprintf(`ls -d %s >%s 2>&1; echo "env=$TAKT_SEAT_LOCKS" >>%s`, m.lock(), seen, seen)
	f.wait(f.seated("off", look))
	if raw, _ := os.ReadFile(seen); !strings.Contains(string(raw), "env=\n") || !strings.Contains(string(raw), "No such file") {
		t.Fatalf("with no setting: %s", raw)
	}

	for _, bad := range []string{"one=turn.lock", "one=~/", "~/turn.lock", "one=/"} {
		if _, errOut, code := f.takt("machine", "set", "m1", "--seat-lock", bad); code == 0 {
			t.Errorf("%s was taken: %s", bad, errOut)
		}
	}
	out, _, _ := f.takt("machine", "set", "m1", "--seat-lock", "one="+m.lock())
	t.Logf("%s", out)
	kill(f.coord)
	f.startCoordinator()
	kill(m.cmd)
	f.startWorker("m1")
	f.wait(f.seated("on", look+" # on"))
	if raw, _ := os.ReadFile(seen); !strings.Contains(string(raw), "env="+m.lock()+"\n") || strings.Contains(string(raw), "No such file") {
		t.Fatalf("with the setting: %s", raw)
	}
	out, _, _ = f.takt("fleet")
	if !strings.Contains(out, "one seat lock on m1, "+m.lock()+": free") {
		t.Errorf("takt fleet: %s", out)
	}
	t.Logf("%s", out)

	f.must(f.takt("machine", "set", "m1", "--seat-lock", "one="))
	f.wait(f.seated("off again", look+" # off again"))
	if raw, _ := os.ReadFile(seen); !strings.Contains(string(raw), "env=\n") {
		t.Fatalf("with the setting taken back: %s", raw)
	}
}

// A worker may run with another home folder than its account's, where ~
// would be a lock nobody else ever takes.
func TestSeatLockInTheHomeFolderOfAWorkerWithItsOwn(t *testing.T) {
	f := newFleet(t, "m1")
	m := f.machines["m1"]
	f.must(f.takt("fleet", "set", "--seats", "one=1"))
	f.must(f.takt("machine", "set", "m1", "--seat-lock", "one=~/turn.lock"))
	id := f.seated("home", f.hit("home"))
	const why = "the worker's home folder is not the account's: give the whole path"
	var out string
	f.until("takt fleet says so", 15*time.Second, func() bool {
		out, _, _ = f.takt("fleet")
		return strings.Contains(out, why)
	})
	f.until("the job waits for a person", 15*time.Second, func() bool {
		j := f.job(id)
		return j.State == model.StateQueued && j.WaitNeedsPerson && strings.Contains(j.WaitReason, why)
	})
	if n := f.count("home"); n != 0 {
		t.Errorf("it ran %d times", n)
	}
	t.Logf("%s", out)
	f.must(f.takt("machine", "set", "m1", "--seat-lock", "one="+m.lock()))
	f.until("it runs once the setting is right", 15*time.Second, func() bool { return f.count("home") == 1 })
	if j := f.wait(id); j.State != model.StateDone {
		t.Errorf("with the whole path it ended %s (%s)", j.State, j.Reason)
	}
}

// A job makes the folder before its program starts, and names itself in it
// without a word of its arguments.
func TestSeatLockIsHeldWhileTheProgramRuns(t *testing.T) {
	f := lockFleet(t, "m1")
	m := f.machines["m1"]
	seen := filepath.Join(f.dir, "seen")
	id := f.seated("held", fmt.Sprintf("cat %s/holder >%s; : a-secret-argument; %s", m.lock(), seen, f.hit("held")))
	if j := f.wait(id); j.State != model.StateDone {
		t.Fatalf("it ended %s (%s)", j.State, j.Reason)
	}
	raw, _ := os.ReadFile(seen)
	want := regexp.MustCompile(`^who: Takt job pool\njob: ` + id + `-r0\nfrom: .+\npurpose: sh\nstarted: \d{4}-\d\d-\d\dT\S+\n$`)
	if !want.Match(raw) {
		t.Errorf("holder, as the program saw it:\n%s", raw)
	}
	t.Logf("holder, as the program saw it:\n%s", raw)
	f.until("the lock is gone", 20*time.Second, func() bool { return !m.locked() })
	f.until("the seat is free", 20*time.Second, func() bool { return f.seatsHeld() == 0 })
}

// While somebody else has the lock the job goes to another machine, or
// waits without having run, and starts soon after the lock is gone.
func TestSeatLockHeldBySomebodyElse(t *testing.T) {
	f := lockFleet(t, "m1", "m2")
	m1, m2 := f.machines["m1"], f.machines["m2"]
	f.someoneElse(m1)
	if j := f.wait(f.seated("elsewhere", f.hit("elsewhere"))); j.State != model.StateDone || j.Machine != "m2" {
		t.Fatalf("it ended %s on %s (%s)", j.State, j.Machine, j.Reason)
	}
	f.until("the seat is free", 20*time.Second, func() bool { return f.seatsHeld() == 0 && !m2.locked() })

	f.someoneElse(m2)
	time.Sleep(3 * time.Second) // a probe sees it
	r := f.startRun("waits", oneSeat...)
	f.untilNamed("waits", model.StateQueued, 60*time.Second)
	began := time.Now()
	for time.Since(began) < 45*time.Second { // longer than a wait on a person may last
		if n := f.count("waits"); n != 0 {
			t.Fatalf("it ran beside the lock's holder")
		}
		time.Sleep(500 * time.Millisecond)
	}
	j := f.named("waits")
	if j.State != model.StateQueued || j.WaitNeedsPerson || !strings.Contains(j.WaitReason, "who: a build script, purpose: release") {
		t.Errorf("%s, needs a person %v: %s", j.State, j.WaitNeedsPerson, j.WaitReason)
	}
	t.Logf("queue: %s\n  %s", j.WaitShort, j.WaitReason)
	out, _, _ := f.takt("fleet")
	t.Logf("takt fleet:\n%s", out)
	if out, _, _ = f.takt("status"); !strings.Contains(out, "m1: its seat lock is taken (one: who: a build script, purpose: release)") {
		t.Errorf("it doesn't say who has the lock")
	}
	t.Logf("takt status:\n%s", out)
	f.letGo(m2)
	freed := time.Now()
	f.until("it runs", 15*time.Second, func() bool { return f.count("waits") == 1 })
	t.Logf("it ran %.1fs after the lock was gone", time.Since(freed).Seconds())
	if code := r.exit(); code != 0 {
		t.Errorf("exit %d: %s", code, r.err.String())
	}
	t.Logf("takt run said:\n%s", r.err.String())
	if m1.holder() == "" {
		t.Error("the other lock was touched")
	}
}

// Jobs and a program outside Takt take turns, whoever comes first.
func TestSeatLockTakesTurnsWithAProgramOutside(t *testing.T) {
	f := lockFleet(t, "m1")
	m := f.machines["m1"]
	busy, stop := filepath.Join(f.dir, "busy"), filepath.Join(f.dir, "stop")
	both := filepath.Join(f.dir, "both")
	outside := exec.Command("sh", "-c", fmt.Sprintf(`while [ ! -e %s ]; do
  if mkdir %s 2>/dev/null; then
    echo "who: outside" >%s/holder; mkdir %s || echo outside >>%s; sleep 0.4; rmdir %s; rm %s/holder; rmdir %s; echo turn
  fi
  sleep 0.7
done`, stop, m.lock(), m.lock(), busy, both, busy, m.lock(), m.lock()))
	var turns strings.Builder
	outside.Stdout = &turns
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 6 {
		name := fmt.Sprintf("turn%d", i)
		ids = append(ids, f.seated(name, fmt.Sprintf("mkdir %s || echo %s >>%s; sleep 0.5; rmdir %s; %s", busy, name, both, busy, f.hit(name))))
	}
	for i, id := range ids {
		if j := f.wait(id); j.State != model.StateDone || f.count(fmt.Sprintf("turn%d", i)) != 1 {
			t.Errorf("%s ended %s after %d runs (%s)", id, j.State, f.count(fmt.Sprintf("turn%d", i)), j.Reason)
		}
	}
	_ = os.WriteFile(stop, nil, 0o600)
	_ = outside.Wait()
	if raw, err := os.ReadFile(both); err == nil {
		t.Errorf("two at once: %s", raw)
	}
	log, _ := os.ReadFile(f.log.Name())
	t.Logf("the program outside had %d turns beside 6 jobs; %d starts came too late and ran nothing",
		strings.Count(turns.String(), "turn"), strings.Count(string(log), "the one seat lock on m1 is taken"))
}

// However a job ends, the folder stays until nothing of it is left, and
// then goes, unless it is somebody else's by then.
func TestSeatLockGoesWithTheJob(t *testing.T) {
	f := lockFleet(t, "m1")
	m := f.machines["m1"]
	// Each leaves a process behind that has its own session and no parent.
	daemon := func(name string) string {
		return fmt.Sprintf(`perl -e 'use POSIX; exit if fork; POSIX::setsid(); exit if fork; open(F,">",shift); print F $$; close F; sleep 1 while 1' %s`, filepath.Join(f.dir, name+".pid"))
	}
	pid := func(name string) int {
		var n int
		raw, _ := os.ReadFile(filepath.Join(f.dir, name+".pid"))
		_, _ = fmt.Sscan(string(raw), &n)
		return n
	}
	gone := func(name string) {
		t.Helper()
		early := false
		f.until("the lock of "+name+" is gone", 120*time.Second, func() bool {
			free := !m.locked()
			early = early || free && syscall.Kill(pid(name), 0) == nil
			return free
		})
		if early {
			t.Errorf("%s: the lock went before its last process", name)
		}
		t.Logf("%s: its last process ended, then the lock went", name)
	}
	runs := func(name string) {
		t.Helper()
		f.until(name+" runs", 60*time.Second, func() bool { return pid(name) > 0 && m.locked() })
	}

	f.seated("ends", daemon("ends")+"; sleep 1")
	runs("ends")
	gone("ends")
	fails := f.seated("fails", daemon("fails")+"; sleep 1; exit 3")
	runs("fails")
	gone("fails")
	if j := f.wait(fails); j.State != model.StateFailed {
		t.Errorf("fails ended %s", j.State)
	}
	stopped := f.seated("stopped", daemon("stopped")+"; sleep 100")
	runs("stopped")
	if err := f.client.Cancel(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	gone("stopped")
	f.must(f.takt("fleet", "set", "--caller-lease", "1m"))
	f.addCaller("desk")
	r := f.callFrom("desk", "caller", daemon("caller")+"; sleep 101", oneSeat...)
	runs("caller")
	kill(r.cmd)
	gone("caller")

	swapped := f.seated("swapped", daemon("swapped")+"; sleep 102")
	runs("swapped")
	f.letGo(m)
	f.someoneElse(m)
	if err := f.client.Cancel(t.Context(), swapped); err != nil {
		t.Fatal(err)
	}
	f.until("the seat is free", 60*time.Second, func() bool { return f.seatsHeld() == 0 })
	if !strings.Contains(m.holder(), "a build script") {
		t.Errorf("somebody else's lock was taken away: %q", m.holder())
	}
	left, _ := filepath.Glob(m.lock() + ".*")
	if len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

// A worker that died with a job's lock takes it away once it is back and
// the job is proven gone. Without that proof it stays, and says so.
func TestSeatLockAfterACrash(t *testing.T) {
	f := lockFleet(t, "m1")
	m := f.machines["m1"]
	crash := func(name string) (id string) {
		t.Helper()
		id = f.seated(name, f.hit(name)+"; sleep 200 # "+name, "--rerun", "before-start")
		f.until(name+" runs", 60*time.Second, func() bool { return f.count(name) == 1 })
		kill(m.cmd)
		runner := m.runnerPID(id, 0)
		_ = exec.Command("pkill", "-KILL", "-P", fmt.Sprint(runner)).Run()
		_ = syscall.Kill(runner, syscall.SIGKILL)
		if !strings.Contains(m.holder(), id) {
			t.Fatalf("after the crash the lock says %q", m.holder())
		}
		return id
	}

	crash("crashed")
	f.startWorker("m1")
	f.until("the lock is gone", 60*time.Second, func() bool { return !m.locked() })
	if j := f.wait(f.seated("next", f.hit("next"))); j.State != model.StateDone {
		t.Errorf("next ended %s (%s)", j.State, j.Reason)
	}
	f.until("the seat is free", 20*time.Second, func() bool { return f.seatsHeld() == 0 && !m.locked() })

	// No record of its processes is left.
	id := crash("unproven")
	if err := os.Remove(filepath.Join(m.jobsDir(), id+"-r0", "tree")); err != nil {
		t.Fatal(err)
	}
	f.startWorker("m1")
	f.until("takt fleet says why", 60*time.Second, func() bool {
		out, _, _ := f.takt("fleet")
		return strings.Contains(out, "no record of its processes")
	})
	time.Sleep(5 * time.Second)
	if !strings.Contains(m.holder(), id) {
		t.Errorf("the lock went without proof: %q", m.holder())
	}
	out, _, _ := f.takt("fleet")
	t.Logf("takt fleet:\n%s", out)

	// Somebody else's, however old, outlives any restart.
	f.must(f.takt("fleet", "free-seat", id))
	f.letGo(m)
	f.someoneElse(m)
	old := time.Now().AddDate(-1, 0, 0)
	_ = os.Chtimes(filepath.Join(m.lock(), "holder"), old, old)
	_ = os.Chtimes(m.lock(), old, old)
	kill(m.cmd)
	f.startWorker("m1")
	time.Sleep(5 * time.Second)
	if !strings.Contains(m.holder(), "a build script") {
		t.Errorf("somebody else's lock was taken away: %q", m.holder())
	}
}

// A job inside the one that holds the seat doesn't take the lock again,
// and is told that it is held.
func TestSeatLockInsideASeat(t *testing.T) {
	f := lockFleet(t, "m1", "m2")
	seen := filepath.Join(f.dir, "seen")
	script := filepath.Join(f.dir, "asks.sh")
	if err := os.WriteFile(script, []byte(`case ":$TAKT_SEAT_LOCKS:" in
*":$HOME/turn.lock:"*) echo "held for me" ;;
*) echo "not held" ;;
esac >`+seen+"\ncat $HOME/turn.lock/holder >>"+seen+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	id := f.seated("outer", f.inner("within", "sh "+script, oneSeat...)+"; ls -d $HOME/turn.lock >"+seen+".after")
	f.wait(id)
	exit, said := f.innerEnd("within")
	raw, _ := os.ReadFile(seen)
	if exit != "0" || !strings.HasPrefix(string(raw), "held for me\n") || !strings.Contains(string(raw), id) {
		t.Fatalf("exit %s: %s\n%s", exit, said, raw)
	}
	t.Logf("the inner job saw:\n%s", raw)
	if raw, _ := os.ReadFile(seen + ".after"); len(raw) == 0 {
		t.Error("the inner job's end took the outer one's lock")
	}
	f.until("the lock is gone", 30*time.Second, func() bool {
		return !f.machines["m1"].locked() && !f.machines["m2"].locked()
	})
}
