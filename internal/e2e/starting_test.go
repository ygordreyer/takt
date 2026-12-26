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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// starving makes name's worker one whose jobs get no processor time while
// it is on: what lowers a job's priority stops itself before it becomes the
// job.
type starving struct {
	f    *fleet
	dir  string
	woke map[int]bool
}

func (f *fleet) addStarvingMachine(name string) *starving {
	f.t.Helper()
	s := &starving{f: f, dir: filepath.Join(f.dir, "starve-"+name), woke: map[int]bool{}}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	for _, tool := range []string{"nice", "taskpolicy"} {
		real, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in true|*\" true\") exec %[2]s \"$@\";; esac # the worker's own test of the processor\nif [ -e %[1]s/on ]; then echo $$ >> %[1]s/stopped; kill -STOP $$; fi\nexec %[2]s \"$@\"\n", s.dir, real)
		if err := os.WriteFile(filepath.Join(s.dir, tool), []byte(script), 0o755); err != nil {
			f.t.Fatal(err)
		}
	}
	s.on()
	f.addWorker(&machine{name: name, env: []string{"PATH=" + s.dir + string(os.PathListSeparator) + os.Getenv("PATH")}})
	f.t.Cleanup(s.wake)
	return s
}

func (s *starving) on() {
	if err := os.WriteFile(filepath.Join(s.dir, "on"), nil, 0o600); err != nil {
		s.f.t.Fatal(err)
	}
}

func (s *starving) off() { _ = os.Remove(filepath.Join(s.dir, "on")) }

// stopped are the processes that wait for processor time.
func (s *starving) stopped() []int {
	raw, _ := os.ReadFile(filepath.Join(s.dir, "stopped"))
	var pids []int
	for _, l := range strings.Fields(string(raw)) {
		if pid, _ := strconv.Atoi(l); pid > 1 && !s.woke[pid] {
			pids = append(pids, pid)
		}
	}
	return pids
}

// forget starts the list anew: a number comes back after enough processes.
func (s *starving) forget() {
	_ = os.Remove(filepath.Join(s.dir, "stopped"))
	s.woke = map[int]bool{}
}

func (s *starving) wake() {
	for _, pid := range s.stopped() {
		s.woke[pid] = true
		_ = syscall.Kill(pid, syscall.SIGCONT)
	}
}

func (f *fleet) shownState(id string) string {
	f.t.Helper()
	out, errOut, code := f.takt("status", "--json")
	f.must(out, errOut, code)
	var st model.StatusSummary
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		f.t.Fatal(err)
	}
	for _, js := range [][]model.Job{st.Running, st.Queued, st.Recent} {
		for _, j := range js {
			if j.ID == id {
				return string(j.State)
			}
		}
	}
	return ""
}

// A job whose machine gives it no processor time leaves before it started,
// runs elsewhere, and isn't started by the machine it left.
func TestAJobThatDoesNotStartLeaves(t *testing.T) {
	f := newFleet(t, "m2")
	s := f.addStarvingMachine("m1")
	f.must(f.takt("fleet", "set", "--start-limit", "3s"))
	for _, policy := range []string{model.RerunAlways, model.RerunBeforeStart} {
		name := "stuck-" + policy
		f.must(f.takt("machine", "set", "m2", "--jobs", "off"))
		id := f.submit(f.hit(name), "--rerun", policy, "--name", name)
		f.until("it is stuck", 40*time.Second, func() bool { return len(s.stopped()) > 0 })
		if st := f.shownState(id); st != "starting" {
			t.Errorf("shown as %q", st)
		}
		time.Sleep(4 * time.Second)
		if j := f.job(id); j.Machine != "m1" || j.State != model.StateRunning {
			t.Errorf("with nowhere to go it is %s on %q", j.State, j.Machine)
		}
		f.must(f.takt("machine", "set", "m2", "--jobs", "on"))
		end := f.wait(id)
		if end.State != model.StateDone || end.Machine != "m2" || end.Retries != 0 {
			t.Errorf("ended %s on %s after %d retries (%s)", end.State, end.Machine, end.Retries, end.Reason)
		}
		s.wake()
		time.Sleep(2 * time.Second)
		if n := f.count(name); n != 1 {
			t.Errorf("%s: ran %d times", name, n)
		}
	}
}

// The machine gets its processor back around the moment the job is taken
// from it, again and again: the job runs once, here or there.
func TestALateWakeUpRacesTheTakeBack(t *testing.T) {
	f := newFleet(t, "m2")
	s := f.addStarvingMachine("m1")
	f.must(f.takt("fleet", "set", "--start-limit", "1s"))
	rounds := 8
	if n, _ := strconv.Atoi(os.Getenv("TAKT_E2E_RACES")); n > 0 {
		rounds = n
	}
	seed := time.Now().UnixNano()
	rnd := rand.New(rand.NewSource(seed))
	on := map[string]int{}
	for r := range rounds {
		// m2 opens once all are stuck on m1.
		f.must(f.takt("machine", "set", "m2", "--jobs", "off"))
		const batch = 4
		ids := map[string]string{}
		for i := range batch {
			name := fmt.Sprintf("race-%d-%d", r, i)
			policy := []string{model.RerunAlways, model.RerunBeforeStart}[i%2]
			ids[name] = f.submit(f.hit(name), "--rerun", policy, "--name", name, "--mem", "64M")
		}
		for start := time.Now(); len(s.stopped()) != batch; time.Sleep(100 * time.Millisecond) {
			if time.Since(start) > 60*time.Second {
				out, _, _ := f.takt("status")
				t.Fatalf("round %d: %d of %d are stuck\n%s", r, len(s.stopped()), batch, out)
			}
		}
		var wg sync.WaitGroup
		for _, pid := range s.stopped() {
			s.woke[pid] = true
			// The take-back is tried within 5 seconds of m2 opening.
			after := time.Duration(rnd.Intn(5500)) * time.Millisecond
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(after)
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}()
		}
		f.must(f.takt("machine", "set", "m2", "--jobs", "on"))
		for name, id := range ids {
			end := f.wait(id)
			on[end.Machine]++
			if end.State != model.StateDone {
				t.Errorf("%s ended %s (%s)", name, end.State, end.Reason)
			}
		}
		wg.Wait()
		time.Sleep(500 * time.Millisecond)
		s.forget()
		for name := range ids {
			if n := f.count(name); n != 1 {
				t.Errorf("seed %d: %s ran %d times", seed, name, n)
			}
		}
	}
	t.Logf("%d jobs, ended on: %v", rounds*4, on)
}

// Something dies after the coordinator permitted the start and before the
// command runs, or can't be reached when the start asks.
func TestKillsBetweenPermissionAndStart(t *testing.T) {
	f := newFleet(t, "m2")
	s := f.addStarvingMachine("m1")
	file := func(id, name string) string { return filepath.Join(f.machines["m1"].jobsDir(), id+"-r0", name) }
	there := func(path string) func() bool {
		return func() bool { _, err := os.Stat(path); return err == nil }
	}
	for _, c := range []struct {
		name   string
		break_ func(id string)
	}{
		{"runner", func(id string) {
			pid := f.machines["m1"].runnerPID(id, 0)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			f.until("the runner is gone", 10*time.Second, func() bool { return syscall.Kill(pid, 0) != nil })
		}},
		{"worker", func(string) { kill(f.machines["m1"].cmd); f.startWorker("m1") }},
		{"coordinator", func(string) { kill(f.coord); f.startCoordinator(); f.untilOnline("m1"); f.untilOnline("m2") }},
		{"limit", func(id string) { f.must(f.takt("fleet", "set", "--start-limit", "1s")) }},
	} {
		for _, policy := range []string{model.RerunAlways, model.RerunBeforeStart} {
			name := c.name + "-" + policy
			t.Run(name, func(t *testing.T) {
				old := f.t
				f.t = t
				defer func() { f.t = old }()
				f.must(f.takt("fleet", "set", "--start-limit", "60s"))
				f.must(f.takt("machine", "set", "m2", "--jobs", "off"))
				s.on()
				id := f.submit(f.hit(name), "--rerun", policy, "--name", name)
				f.until("it is stuck", 40*time.Second, func() bool { return len(s.stopped()) > 0 })
				s.off()
				pid := s.stopped()[0]
				kill(f.coord)
				s.wake()
				f.until("it asks", 10*time.Second, there(file(id, "ask")))
				time.Sleep(time.Second)
				if f.count(name) != 0 {
					t.Fatal("it started with no coordinator to ask")
				}
				_ = syscall.Kill(pid, syscall.SIGSTOP)
				defer syscall.Kill(pid, syscall.SIGCONT)
				f.startCoordinator()
				f.until("it is permitted", 60*time.Second, there(file(id, "permit")))
				if there(file(id, "launch"))() {
					t.Fatal("it started while stopped")
				}
				f.must(f.takt("machine", "set", "m2", "--jobs", "on"))
				c.break_(id)
				if c.name == "limit" {
					f.until("it left", 30*time.Second, func() bool { return f.count(name) > 0 })
				}
				_ = syscall.Kill(pid, syscall.SIGCONT)
				end := f.wait(id)
				if end.State != model.StateDone {
					t.Errorf("ended %s (%s)", end.State, end.Reason)
				}
				time.Sleep(1500 * time.Millisecond)
				if n := f.count(name); n != 1 {
					t.Errorf("ran %d times", n)
				}
				t.Logf("ended on %s", end.Machine)
			})
		}
	}
}

// A job goes where the program its command begins with is, and is refused
// when that is nowhere. tool:NAME asks the same beforehand.
func TestAJobGoesWhereItsProgramIs(t *testing.T) {
	f := newFleet(t)
	bins := map[string]string{}
	for _, name := range []string{"m1", "m2"} {
		bins[name] = filepath.Join(f.dir, "bin-"+name)
		if err := os.MkdirAll(bins[name], 0o755); err != nil {
			t.Fatal(err)
		}
		f.addWorker(&machine{name: name, env: []string{"PATH=" + bins[name] + string(os.PathListSeparator) + os.Getenv("PATH")}})
	}
	install := func(machine, tool string) {
		if err := os.WriteFile(filepath.Join(bins[machine], tool), []byte("#!/bin/sh\n"+f.hit(tool)+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	args := func(tool string, more ...string) []string {
		a := append([]string{"run", "--cores", "1", "--isolation", "native", "--no-cache"}, more...)
		return append(a, "--", tool, "x")
	}
	native := []string{"--feature", hostFeature()}

	install("m2", "tkprobe")
	for i := range 4 {
		out, errOut, code := f.takt(args("tkprobe", append([]string{"--name", fmt.Sprint("t", i)}, native...)...)...)
		if code != 0 || !strings.Contains(errOut, "on m2") {
			t.Fatalf("exit %d: %s%s", code, out, errOut)
		}
	}
	if n := f.count("tkprobe"); n != 4 {
		t.Errorf("ran %d times", n)
	}

	// Nowhere: nothing starts, and the exit code isn't the shell's own.
	_, errOut, code := f.takt(args("tknowhere", native...)...)
	if code != model.ExitNoProgram || !strings.Contains(errOut, "tknowhere") || !strings.Contains(errOut, "m1") || !strings.Contains(errOut, "m2") {
		t.Errorf("exit %d: %s", code, errOut)
	}
	// Installed now, it runs at once.
	install("m1", "tknowhere")
	if _, errOut, code = f.takt(args("tknowhere", native...)...); code != 0 || !strings.Contains(errOut, "on m1") {
		t.Errorf("after it was installed: exit %d: %s", code, errOut)
	}
	// Quoted, it is looked up as sh would.
	if err := os.WriteFile(filepath.Join(bins["m2"], "tk probe"), []byte("#!/bin/sh\n"+f.hit("spaced")+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	one := func(command string) (string, int) {
		_, errOut, code := f.takt(append(append([]string{"run", "--cores", "1", "--isolation", "native", "--no-cache"}, native...), "--", command)...)
		return errOut, code
	}
	for command, name := range map[string]string{`"/nowhere/prog" x`: "/nowhere/prog", `/no\ where/prog x`: "/no where/prog", `'tk absent' x`: "tk absent"} {
		if errOut, code := one(command); code != model.ExitNoProgram || !strings.Contains(errOut, name) || !strings.Contains(errOut, "m1") || !strings.Contains(errOut, "m2") {
			t.Errorf("%s: exit %d: %s", command, code, errOut)
		}
	}
	for _, command := range []string{`"tk probe" x`, `tk\ probe x`} {
		if errOut, code := one(command); code != 0 || !strings.Contains(errOut, "on m2") {
			t.Errorf("%s: exit %d: %s", command, code, errOut)
		}
	}
	if errOut, code := one(`"$NOTHING/prog" x`); code != 127 {
		t.Errorf("a variable: exit %d: %s", code, errOut)
	}
	// A command that goes on without it is left alone.
	if _, errOut, code = f.takt(append(append([]string{"run", "--cores", "1", "--isolation", "native"}, native...), "tkabsent || true")...); code != 0 {
		t.Errorf("exit %d: %s", code, errOut)
	}
	// The job's own search path counts.
	if _, errOut, code = f.takt(args("tkprobe", append([]string{"--env", "PATH=/usr/bin:/bin"}, native...)...)...); code != model.ExitNoProgram {
		t.Errorf("with a PATH of its own: exit %d: %s", code, errOut)
	}

	for range 3 {
		id := f.submit("tkprobe", "--feature", hostFeature()+",tool:tkprobe", "--no-cache")
		if end := f.wait(id); end.State != model.StateDone || end.Machine != "m2" {
			t.Errorf("tool:tkprobe ended %s on %s (%s)", end.State, end.Machine, end.Reason)
		}
	}
	if _, errOut, code = f.takt(args("sh", "--feature", hostFeature()+",tool:tkabsent")...); code == 0 || !strings.Contains(errOut, "no machine has tkabsent") {
		t.Errorf("tool:tkabsent: exit %d: %s", code, errOut)
	}
	ms, err := f.client.Machines(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		raw, _ := json.Marshal(m.Tools)
		if strings.Contains(string(raw), "/") {
			t.Errorf("%s tells where its programs are: %s", m.Name, raw)
		}
	}
}

// A machine with an older worker, which can't ask, still runs jobs.
func TestAWorkerThatCannotAsk(t *testing.T) {
	old := os.Getenv("TAKT_E2E_OLD_TAKT")
	if old == "" {
		t.Skip("TAKT_E2E_OLD_TAKT names an older takt")
	}
	f := newFleet(t)
	f.addWorker(&machine{name: "m1", bin: old})
	end := f.wait(f.submit(f.hit("old"), "--name", "old"))
	if end.State != model.StateDone || end.Starting || f.count("old") != 1 {
		t.Errorf("ended %s (%s), starting %v, ran %d times", end.State, end.Reason, end.Starting, f.count("old"))
	}
}
