//go:build !windows

package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// cable is the network between a caller on another computer and the
// coordinator.
type cable struct {
	addr string
	to   string
	mu   sync.Mutex
	open sync.Cond
	out  bool
	all  map[net.Conn]bool
}

func newCable(t *testing.T, to string) *cable {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &cable{addr: l.Addr().String(), to: to, all: map[net.Conn]bool{}}
	c.open.L = &c.mu
	go func() {
		for {
			near, err := l.Accept()
			if err != nil {
				return
			}
			go c.carry(near)
		}
	}()
	t.Cleanup(func() { _ = l.Close(); c.join(); c.drop() })
	return c
}

func (c *cable) carry(near net.Conn) {
	defer near.Close()
	c.through()
	far, err := net.Dial("tcp", c.to)
	if err != nil {
		return
	}
	defer far.Close()
	c.mu.Lock()
	c.all[near], c.all[far] = true, true
	c.mu.Unlock()
	done := make(chan struct{}, 2)
	pass := func(to, from net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := from.Read(buf)
			c.through() // what is sent into a cut arrives after it, a goodbye too
			if n > 0 {
				if _, werr := to.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}
	go pass(far, near)
	go pass(near, far)
	<-done
	c.mu.Lock()
	delete(c.all, near)
	delete(c.all, far)
	c.mu.Unlock()
}

func (c *cable) through() {
	c.mu.Lock()
	for c.out {
		c.open.Wait()
	}
	c.mu.Unlock()
}

func (c *cable) cut()  { c.mu.Lock(); c.out = true; c.mu.Unlock() }
func (c *cable) join() { c.mu.Lock(); c.out = false; c.open.Broadcast(); c.mu.Unlock() }

// drop breaks the connections there are.
func (c *cable) drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for conn := range c.all {
		_ = conn.Close()
	}
}

// addCaller makes a computer whose people run takt from there, and which
// takes no jobs. Its takt reaches the coordinator through the cable.
func (f *fleet) addCaller(name string) *cable {
	f.t.Helper()
	f.addMachine(name)
	f.must(f.takt("machine", "set", name, "--jobs", "off"))
	c := newCable(f.t, f.linkAddr)
	var cfg link.WorkerConfig
	raw, err := os.ReadFile(f.machines[name].config())
	if err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		f.t.Fatal(err)
	}
	cfg.URL, cfg.URLs = "https://"+c.addr, nil
	raw, _ = json.Marshal(cfg)
	home := filepath.Join(f.dir, name+"-people")
	path := filepath.Join(home, ".config", "takt", "worker.json")
	if runtime.GOOS == "darwin" {
		path = filepath.Join(home, "Library", "Application Support", "takt", "worker.json")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		f.t.Fatal(err)
	}
	return c
}

// callFrom is startRun on the computer a caller was added as.
func (f *fleet) callFrom(caller, name, command string, flags ...string) *waitingRun {
	f.t.Helper()
	r := &waitingRun{name: name}
	args := append([]string{"run", "--cores", "1", "--mem", "64M", "--isolation", "native", "--feature", hostFeature(), "--name", name}, flags...)
	r.cmd = exec.Command(taktBin, append(args, "--", "sh", "-c", command)...)
	r.cmd.Dir, r.cmd.Env = f.repo, f.env(caller+"-people")
	r.cmd.Stdout, r.cmd.Stderr = &r.out, &r.err
	if err := r.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { kill(r.cmd) })
	return r
}

// shut makes jobs with the seat it names wait until open.
func (f *fleet) shut() (seat string, open func()) {
	f.t.Helper()
	f.must(f.takt("fleet", "set", "--seats", "door=1"))
	key := filepath.Join(f.dir, "key")
	f.submit(f.hit("door")+"; "+untilThere(key), "--seat", "door=1", "--name", "door", "--mem", "64M")
	f.until("the door is shut", 60*time.Second, func() bool { return f.count("door") == 1 })
	return "door=1", func() {
		if err := os.WriteFile(key, nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

func untilThere(path string) string { return "while [ ! -e " + path + " ]; do sleep 0.2; done" }

// named is the newest job called name.
func (f *fleet) named(name string) model.Job {
	st, err := f.client.Status(f.t.Context())
	if err != nil {
		return model.Job{}
	}
	for _, js := range [][]model.Job{st.Running, st.Queued, st.Recent} {
		for _, j := range js {
			if j.Kind == name {
				return j
			}
		}
	}
	return model.Job{}
}

func (f *fleet) untilNamed(name string, state model.JobState, within time.Duration) model.Job {
	f.t.Helper()
	var j model.Job
	f.until(fmt.Sprintf("%s is %s", name, state), within, func() bool {
		j = f.named(name)
		return j.State == state
	})
	return j
}

const lease = 60 * time.Second

// A caller on another computer that is killed takes its job with it,
// wherever the job is, and so does one that is only silent.
func TestAKilledRemoteCallerTakesItsJobAlong(t *testing.T) {
	f := newFleet(t, "m1")
	f.addCaller("desk")
	s := f.addStarvingMachine("m2")
	mark := func(name string) string { return f.hit(name) + "; sleep 400; " + f.hit(name+"-after") }

	running := []*waitingRun{
		f.callFrom("desk", "run-once", mark("run-once"), "--machine", "m1", "--rerun", "before-start"),
		f.callFrom("desk", "run-never", mark("run-never"), "--machine", "m1", "--rerun", "never"),
		f.callFrom("desk", "run-always", mark("run-always"), "--machine", "m1", "--rerun", "always"),
	}
	for _, r := range running {
		f.until(r.name+" runs", 60*time.Second, func() bool { return f.count(r.name) == 1 })
	}
	f.must(f.taktAs("desk-people", "run", "--detach", "-q", "--cores", "1", "--mem", "64M", "--isolation", "native", "--feature", hostFeature(),
		"--name", "detached", "--machine", "m1", "--rerun", "never", "--", "sh", "-c", mark("detached")))
	f.until("the detached job runs", 60*time.Second, func() bool { return f.count("detached") == 1 })

	starting := f.callFrom("desk", "starting", f.hit("starting"), "--machine", "m2", "--rerun", "before-start")
	f.until("a job is starting", 60*time.Second, func() bool { return len(s.stopped()) == 1 })

	seat, open := f.shut()
	var queued []*waitingRun
	for _, policy := range []string{model.RerunAlways, model.RerunBeforeStart, model.RerunNever} {
		queued = append(queued, f.callFrom("desk", "queued-"+policy, f.hit("queued-"+policy), "--seat", seat, "--rerun", policy))
	}
	silent := f.callFrom("desk", "silent", f.hit("silent"), "--seat", seat, "--rerun", "before-start")
	waited := f.callFrom("desk", "waited", f.hit("waited"), "--seat", seat, "--rerun", "before-start")
	for _, r := range append(queued, silent, waited) {
		f.untilNamed(r.name, model.StateQueued, 60*time.Second)
	}
	// Someone else waits for this one, so it stays.
	other := exec.Command(taktBin, "wait", f.named("waited").ID)
	other.Dir, other.Env = f.repo, f.env("client", "TAKT_STATE_DIR="+f.stateDir())
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { kill(other) })
	time.Sleep(time.Second)

	gone := time.Now()
	for _, r := range append(append(running, queued...), starting, waited) {
		kill(r.cmd)
	}
	if err := silent.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(gone.Add(lease - 10*time.Second)))
	for _, name := range []string{"run-once", "run-never", "run-always", "starting", "queued-always", "queued-before-start", "queued-never", "silent", "waited"} {
		if j := f.named(name); j.State.Terminal() || j.ID == "" {
			t.Errorf("%s ended %s before its caller was silent for %s (%s)", name, j.State, lease, j.Reason)
		}
	}
	for _, name := range []string{"queued-always", "queued-before-start", "queued-never", "silent", "starting"} {
		j := f.untilNamed(name, model.StateCancelled, time.Until(gone.Add(lease+30*time.Second)))
		if j.Withdrawn != j.RunsOnce() || j.Reason != coord.ReasonCallerGone {
			t.Errorf("%s: withdrawn %v (%s)", name, j.Withdrawn, j.Reason)
		}
	}
	for _, name := range []string{"run-once", "run-never"} {
		if j := f.untilNamed(name, model.StateCancelled, time.Until(gone.Add(lease+30*time.Second))); j.Withdrawn || j.Reason != coord.ReasonCallerGone {
			t.Errorf("%s: withdrawn %v (%s)", name, j.Withdrawn, j.Reason)
		}
	}
	t.Logf("all ended %s after their callers", time.Since(gone).Round(time.Second))
	for _, name := range []string{"run-always", "detached"} {
		if j := f.named(name); j.State != model.StateRunning {
			t.Errorf("%s is %s (%s)", name, j.State, j.Reason)
		}
	}
	if j := f.named("waited"); j.State != model.StateQueued {
		t.Errorf("a job someone waits for is %s (%s)", j.State, j.Reason)
	}

	// A caller that was only silent hears that its job won't run.
	if err := silent.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if code := silent.exit(); code != 75 || !strings.Contains(silent.err.String(), neverWill) {
		t.Errorf("silent: exit %d: %s", code, silent.err.String())
	}
	s.wake()
	open()
	f.until("the job someone waits for ran", 60*time.Second, func() bool { return f.count("waited") == 1 })
	time.Sleep(3 * time.Second)
	for _, name := range []string{"queued-always", "queued-before-start", "queued-never", "silent", "starting", "run-once-after", "run-never-after"} {
		if n := f.count(name); n != 0 {
			t.Errorf("%s ran %d times with nobody waiting", name, n)
		}
	}
	for _, name := range []string{"run-always", "detached"} {
		f.must(f.takt("cancel", f.named(name).ID))
	}
}

// Cuts under the lease end nothing, and don't add up.
func TestAShortNetworkCutEndsNoJob(t *testing.T) {
	f := newFleet(t, "m1")
	c := f.addCaller("desk")
	finish := filepath.Join(f.dir, "go")
	running := f.callFrom("desk", "running", f.hit("running")+"; "+untilThere(finish), "--machine", "m1", "--rerun", "never")
	f.until("it runs", 60*time.Second, func() bool { return f.count("running") == 1 })
	seat, open := f.shut()
	queued := f.callFrom("desk", "queued", f.hit("queued"), "--seat", seat, "--rerun", "always")
	id := f.untilNamed("queued", model.StateQueued, 60*time.Second).ID
	time.Sleep(time.Second)

	for i, broken := range []bool{false, true, true} {
		c.cut()
		time.Sleep(30 * time.Second)
		if broken {
			c.drop()
		}
		c.join()
		time.Sleep(8 * time.Second)
		for name, want := range map[string]model.JobState{"running": model.StateRunning, "queued": model.StateQueued} {
			if j := f.named(name); j.State != want {
				t.Fatalf("cut %d: %s is %s (%s)", i, name, j.State, j.Reason)
			}
		}
	}
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	open()
	for _, r := range []*waitingRun{running, queued} {
		if code := r.exit(); code != 0 || f.count(r.name) != 1 {
			t.Errorf("%s: exit %d, ran %d times: %s", r.name, code, f.count(r.name), r.err.String())
		}
	}
	if j := f.job(id); j.State != model.StateDone {
		t.Errorf("queued ended %s (%s)", j.State, j.Reason)
	}
}

// A coordinator that is away for a while blames no caller for it: one that
// lives finds its job, one that died meanwhile gets the whole time anew.
func TestACoordinatorRestartEndsNoWaitedJob(t *testing.T) {
	t.Setenv(offlineEnv, "2m") // as in a real one
	f := newFleet(t, "m1")
	f.addCaller("desk")
	finish := filepath.Join(f.dir, "go")
	running := f.callFrom("desk", "running", f.hit("running")+"; "+untilThere(finish), "--machine", "m1", "--rerun", "never")
	f.until("it runs", 60*time.Second, func() bool { return f.count("running") == 1 })
	seat, open := f.shut()
	queued := f.callFrom("desk", "queued", f.hit("queued"), "--seat", seat, "--rerun", "before-start")
	dead := f.callFrom("desk", "dead", f.hit("dead"), "--seat", seat, "--rerun", "before-start")
	for _, name := range []string{"queued", "dead"} {
		f.untilNamed(name, model.StateQueued, 60*time.Second)
	}
	time.Sleep(time.Second)

	kill(f.coord)
	kill(dead.cmd)
	time.Sleep(40 * time.Second)
	f.restartCoordinator()
	f.until("the coordinator answers", 60*time.Second, func() bool {
		_, err := f.client.Machines(t.Context())
		return err == nil
	})
	up := time.Now()
	time.Sleep(lease - 10*time.Second)
	for name, want := range map[string]model.JobState{"running": model.StateRunning, "queued": model.StateQueued, "dead": model.StateQueued} {
		if j := f.named(name); j.State != want {
			t.Fatalf("%s after the restart: %s is %s (%s)", time.Since(up).Round(time.Second), name, j.State, j.Reason)
		}
	}
	// From when its computer links again, which can take its worker 30 seconds.
	f.untilNamed("dead", model.StateCancelled, 75*time.Second)
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	open()
	for _, r := range []*waitingRun{running, queued} {
		if code := r.exit(); code != 0 || f.count(r.name) != 1 {
			t.Errorf("%s: exit %d, ran %d times: %s", r.name, code, f.count(r.name), r.err.String())
		}
	}
	if n := f.count("dead"); n != 0 {
		t.Errorf("a dead caller's job ran %d times", n)
	}
}
