//go:build !windows

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

const neverWill = "It never started and never will"

// races is how often a race test tries: TAKT_E2E_RACES sets more.
func races(n int) int {
	if more, _ := strconv.Atoi(os.Getenv("TAKT_E2E_RACES")); more > 0 {
		return more
	}
	return n
}

// waitingRun is a takt run that waits for its job.
type waitingRun struct {
	cmd  *exec.Cmd
	out  bytes.Buffer // of callFrom only
	err  bytes.Buffer
	name string
}

func (f *fleet) startRun(name string, flags ...string) *waitingRun {
	f.t.Helper()
	r := &waitingRun{name: name}
	args := append([]string{"run", "--cores", "1", "--mem", "64M", "--isolation", "native", "--feature", hostFeature(), "--name", name}, flags...)
	r.cmd = exec.Command(taktBin, append(args, "--", "sh", "-c", f.hit(name))...)
	r.cmd.Dir, r.cmd.Env = f.repo, f.env("client", "TAKT_STATE_DIR="+f.stateDir())
	r.cmd.Stderr = &r.err
	if err := r.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (r *waitingRun) exit() int {
	_ = r.cmd.Wait()
	return r.cmd.ProcessState.ExitCode()
}

func (f *fleet) queued(name string) bool {
	st, err := f.client.Status(context.Background())
	if err != nil {
		return false
	}
	for _, j := range st.Queued {
		if j.Kind == name {
			return true
		}
	}
	return false
}

// Exit 75 means the job will not run, even when a machine opens at the
// moment takt run gives up.
func TestExit75MeansItWillNotRun(t *testing.T) {
	f := newFleet(t, "m1")
	f.must(f.takt("machine", "set", "m1", "--jobs", "off"))
	alone := f.startRun("alone", "--rerun", "before-start")
	never := f.startRun("never", "--rerun", "never")
	always := f.startRun("always", "--rerun", "always")
	for _, r := range []*waitingRun{alone, never} {
		if code := r.exit(); code != 75 || !strings.Contains(r.err.String(), neverWill) {
			t.Errorf("%s: exit %d: %s", r.name, code, r.err.String())
		}
	}
	if code := always.exit(); code != 75 || !strings.Contains(always.err.String(), "stays queued") {
		t.Errorf("always: exit %d: %s", code, always.err.String())
	}

	rnd := rand.New(rand.NewSource(time.Now().UnixNano()))
	codes := map[int]int{}
	for round := range (races(10) + 9) / 10 {
		var runs []*waitingRun
		for i := range 10 {
			runs = append(runs, f.startRun(fmt.Sprintf("open-%d-%d", round, i), "--rerun", "before-start"))
			time.Sleep(time.Duration(rnd.Intn(300)) * time.Millisecond)
		}
		for _, r := range runs {
			f.until(r.name+" is queued", 30*time.Second, func() bool { return f.queued(r.name) })
		}
		// The first of them gives up now, the last some seconds later.
		f.until("the first gives up", 90*time.Second, func() bool { return !f.queued(runs[0].name) })
		time.Sleep(time.Duration(rnd.Intn(1500)) * time.Millisecond)
		f.must(f.takt("machine", "set", "m1", "--jobs", "on"))
		got := map[string]int{}
		for _, r := range runs {
			got[r.name] = r.exit()
			codes[got[r.name]]++
		}
		time.Sleep(3 * time.Second)
		for _, r := range runs {
			want := map[int]int{0: 1, 75: 0}
			if n, ok := want[got[r.name]]; !ok || f.count(r.name) != n {
				t.Errorf("%s: exit %d, ran %d times: %s", r.name, got[r.name], f.count(r.name), r.err.String())
			}
		}
		f.must(f.takt("machine", "set", "m1", "--jobs", "off"))
	}
	t.Logf("exits: %v", codes)
	for _, name := range []string{"alone", "never"} {
		if n := f.count(name); n != 0 {
			t.Errorf("%s ran %d times after exit 75", name, n)
		}
	}
}

// A cancel against a start, at every moment of it.
func TestWithdrawRacesTheStart(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	seed := time.Now().UnixNano()
	rnd := rand.New(rand.NewSource(seed))
	type result struct{ name, id, outcome string }
	var all []result
	seen := map[string]int{}
	total := races(60)
	for len(all) < total {
		const batch = 6
		got := make([]result, batch)
		var wg sync.WaitGroup
		for i := range batch {
			stop := i%2 == 0
			name := fmt.Sprintf("w%d-%v", len(all)+i, stop)
			policy := []string{model.RerunBeforeStart, model.RerunNever}[i/3]
			id := f.submit(f.hit(name), "--rerun", policy, "--name", name, "--mem", "64M")
			after := time.Duration(rnd.Intn(1200)) * time.Millisecond
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(after)
				outcome, err := f.client.Withdraw(context.Background(), id, stop)
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
				got[i] = result{name, id, outcome}
			}()
		}
		wg.Wait()
		all = append(all, got...)
	}
	for _, r := range all {
		seen[strings.Split(r.name, "-")[1]+" "+r.outcome]++
		end := f.wait(r.id)
		if r.outcome == coord.WithdrawnNow {
			if again, err := f.client.Withdraw(context.Background(), r.id, true); again != r.outcome || err != nil {
				t.Errorf("%s: asked again it says %q (%v)", r.name, again, err)
			}
		} else if strings.HasSuffix(r.name, "false") && end.State != model.StateDone {
			t.Errorf("%s was left to run and ended %s (%s)", r.name, end.State, end.Reason)
		}
	}
	time.Sleep(3 * time.Second)
	for _, r := range all {
		n := f.count(r.name)
		if r.outcome == coord.WithdrawnNow && n != 0 || n > 1 {
			t.Errorf("seed %d: %s: %s, and ran %d times", seed, r.name, r.outcome, n)
		}
		if r.outcome == coord.WithdrawUnknown {
			t.Errorf("%s: unknown, with every machine there", r.name)
		}
	}
	t.Logf("%d jobs: %v", len(all), seen)
}

// takt run gives up on jobs in the queue as a machine opens for them.
func TestWithdrawRacesAnOpening(t *testing.T) {
	f := newFleet(t, "m1")
	seed := time.Now().UnixNano()
	rnd := rand.New(rand.NewSource(seed))
	seen := map[string]int{}
	for round := range (races(60) + 9) / 10 {
		f.must(f.takt("machine", "set", "m1", "--jobs", "off"))
		ids := map[string]string{}
		for i := range 10 {
			name := fmt.Sprintf("o%d-%d", round, i)
			ids[name] = f.submit(f.hit(name), "--rerun", "before-start", "--name", name, "--mem", "64M")
		}
		var mu sync.Mutex
		var wg sync.WaitGroup
		got := map[string]string{}
		open := make(chan struct{})
		for name, id := range ids {
			after := time.Duration(rnd.Intn(250)) * time.Millisecond
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-open
				time.Sleep(after)
				outcome, err := f.client.Withdraw(context.Background(), id, false)
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
				mu.Lock()
				got[name] = outcome
				mu.Unlock()
			}()
		}
		close(open)
		f.must(f.takt("machine", "set", "m1", "--jobs", "on"))
		wg.Wait()
		for name, id := range ids {
			seen[got[name]]++
			end, want := f.wait(id), 1
			if got[name] == coord.WithdrawnNow {
				want = 0
			}
			if n := f.count(name); n != want || (want == 1) != (end.State == model.StateDone) {
				t.Errorf("seed %d: %s: %s, ended %s and ran %d times", seed, name, got[name], end.State, n)
			}
		}
	}
	t.Logf("%v", seen)
}

// takt cancel --if-queued against a machine that opens for the job: exit 0
// and a command that ran never go together, and what it leaves alone ends
// as if nobody had asked.
func TestCancelIfQueuedRacesTheStart(t *testing.T) {
	f := newFleet(t, "m1")
	seed := time.Now().UnixNano()
	rnd := rand.New(rand.NewSource(seed))
	seen := map[int]int{}
	var cancelled []string
	for round := range (races(60) + 9) / 10 {
		f.must(f.takt("machine", "set", "m1", "--jobs", "off"))
		type race struct {
			name, id, said string
			code           int
		}
		all := make([]race, 10)
		for i := range all {
			name := fmt.Sprintf("q%d-%d", round, i)
			policy := []string{model.RerunBeforeStart, model.RerunNever, model.RerunAlways}[i%3]
			all[i] = race{name: name, id: f.submit(f.hit(name), "--rerun", policy, "--name", name, "--mem", "64M")}
		}
		open := make(chan struct{})
		var wg sync.WaitGroup
		for i := range all {
			// The first is asked for before the machine opens.
			after := time.Duration(rnd.Intn(400)) * time.Millisecond
			if i == 0 {
				_, all[i].said, all[i].code = f.takt("cancel", "--if-queued", all[i].id)
				continue
			}
			wg.Go(func() {
				<-open
				time.Sleep(after)
				_, all[i].said, all[i].code = f.takt("cancel", "--if-queued", all[i].id)
			})
		}
		close(open)
		time.Sleep(200 * time.Millisecond) // about half of them come before it opens
		f.must(f.takt("machine", "set", "m1", "--jobs", "on"))
		wg.Wait()
		if all[0].code != 0 {
			t.Errorf("%s waited and was left: exit %d: %s", all[0].name, all[0].code, all[0].said)
		}
		for _, r := range all {
			seen[r.code]++
			ran, state := 1, model.StateDone
			switch r.code {
			case 0:
				ran, state = 0, model.StateCancelled
				cancelled = append(cancelled, r.name)
			case model.ExitJobInterrupted:
			default:
				t.Errorf("seed %d: %s: exit %d: %s", seed, r.name, r.code, r.said)
				continue
			}
			end := f.wait(r.id)
			if n := f.count(r.name); n != ran || end.State != state {
				t.Errorf("seed %d: %s: exit %d, ended %s and ran %d times", seed, r.name, r.code, end.State, n)
			}
			if _, said, code := f.takt("cancel", "--if-queued", r.id); code != r.code {
				t.Errorf("%s: exit %d, asked again %d: %s", r.name, r.code, code, said)
			}
		}
	}
	// A late start would show by now.
	time.Sleep(3 * time.Second)
	for _, name := range cancelled {
		if n := f.count(name); n != 0 {
			t.Errorf("seed %d: %s ran %d times after it was cancelled", seed, name, n)
		}
	}
	t.Logf("exits: %v", seen)
}

// A signal that comes while the job's output is on its way still gets an
// answer. Nobody reads the output here, so the command stands still in it.
func TestSignalWhileTheResultArrives(t *testing.T) {
	f := newFleet(t, "m1")
	cmd := exec.Command(taktBin, "run", "--cores", "1", "--mem", "64M", "--isolation", "native", "--feature", hostFeature(),
		"--name", "late", "--rerun", "before-start", "--", "sh", "-c", f.hit("late")+"; head -c 400000 /dev/zero | tr '\\0' x")
	cmd.Dir, cmd.Env = f.repo, f.env("client", "TAKT_STATE_DIR="+f.stateDir())
	var said bytes.Buffer
	cmd.Stderr = &said
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(out, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 143 || !strings.Contains(said.String(), "was over already") {
		t.Errorf("exit %d: %s", code, said.String())
	}
	if n := f.count("late"); n != 1 {
		t.Errorf("ran %d times", n)
	}
}

// Ctrl+C and SIGTERM at any moment of a takt run: what it says about the
// job holds.
func TestSignalsWhileWaiting(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	seed := time.Now().UnixNano()
	rnd := rand.New(rand.NewSource(seed))
	total := races(40)
	seen := map[string]int{}
	var runs []*waitingRun
	for i := range total {
		sig, want := syscall.SIGTERM, 143
		if i%2 == 0 {
			sig, want = syscall.SIGINT, 130
		}
		r := f.startRun(fmt.Sprintf("s%d", i), "--rerun", "before-start")
		runs = append(runs, r)
		time.Sleep(time.Duration(rnd.Intn(1800)) * time.Millisecond)
		_ = r.cmd.Process.Signal(sig)
		code := r.exit()
		text := r.err.String()
		switch {
		case code == want && strings.Contains(text, neverWill):
			seen["never started"]++
		case code == want && strings.Contains(text, "It had started"):
			seen["had started"]++
		case code == want && strings.Contains(text, "was over already"), code == 0:
			seen["over"]++
		case code == want && !strings.Contains(text, "takt: job "):
			seen["not submitted"]++
		case code == -1 && !strings.Contains(text, "takt: job "):
			seen["not submitted"]++ // it died of the signal
		default:
			t.Errorf("seed %d: %s: exit %d: %s", seed, r.name, code, text)
		}
	}
	time.Sleep(3 * time.Second)
	for _, r := range runs {
		n, text := f.count(r.name), r.err.String()
		if n > 1 || n > 0 && (strings.Contains(text, neverWill) || !strings.Contains(text, "takt: job ")) {
			t.Errorf("seed %d: %s ran %d times: %s", seed, r.name, n, text)
		}
	}
	t.Logf("%d runs: %v", total, seen)
}

// With no coordinator to ask, nobody can say that the job never runs.
func TestGivingUpWithoutACoordinator(t *testing.T) {
	f := newFleet(t, "m1")
	f.must(f.takt("machine", "set", "m1", "--jobs", "off"))
	back, gone := f.startRun("back", "--rerun", "before-start"), f.startRun("gone", "--rerun", "before-start")
	f.until("both are queued", 30*time.Second, func() bool { return f.queued("back") && f.queued("gone") })
	kill(f.coord)
	_ = back.cmd.Process.Signal(syscall.SIGTERM)
	time.Sleep(time.Second)
	f.startCoordinator() // in time for back
	if code := back.exit(); code != 143 || !strings.Contains(back.err.String(), neverWill) {
		t.Errorf("exit %d: %s", code, back.err.String())
	}
	kill(f.coord)
	_ = gone.cmd.Process.Signal(syscall.SIGTERM)
	if code := gone.exit(); code != 76 || !strings.Contains(gone.err.String(), "may still run") {
		t.Errorf("exit %d: %s", code, gone.err.String())
	}
	f.startCoordinator()
	f.untilOnline("m1")
	f.must(f.takt("machine", "set", "m1", "--jobs", "on"))
	time.Sleep(3 * time.Second)
	if n := f.count("back"); n != 0 {
		t.Errorf("back ran %d times", n)
	}
}
