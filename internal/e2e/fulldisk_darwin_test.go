package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A job whose machine turns out to have no room on its disk never starts
// there: it goes to another one, and with none left its caller hears so,
// not that the command failed.
func TestAJobLeavesAFullDisk(t *testing.T) {
	f := newFleet(t, "m2")
	at := f.onSmallDisk("m1", "1g")
	f.addMachine("m1")
	f.must(f.takt("machine", "set", "m2", "--jobs", "off"))
	jobs := f.machines["m1"].jobsDir()

	// The disk fills up after a job was placed there and before it starts,
	// so no probe could say so.
	big, filler := filepath.Join(at, "big"), filepath.Join(at, "filler")
	fill(t, big, at, 12)
	second, name := "", ""
	for i := 0; second == ""; i++ {
		if i == 8 {
			t.Fatal("no job was turned down")
		}
		f.until("m1 has room", 60*time.Second, func() bool { m, _ := f.machine("m1"); return !m.DiskFull(10) })
		name = fmt.Sprintf("second-%d", i)
		stop := make(chan struct{})
		known, _ := filepath.Glob(filepath.Join(jobs, "*"))
		go func() {
			for {
				if now, _ := filepath.Glob(filepath.Join(jobs, "*")); len(now) > len(known) {
					fill(t, filler, at, 8)
					return
				}
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
			}
		}()
		id := f.submit(f.hit(name), "--name", name)
		f.until("it ended or was turned down", 60*time.Second, func() bool { return f.job(id).Requeues > 0 || f.job(id).State.Terminal() })
		close(stop)
		if j := f.job(id); j.State == model.StateDone {
			_ = os.Remove(filler) // it was faster
			continue
		}
		second = id
	}
	f.must(f.takt("machine", "set", "m2", "--jobs", "on"))
	end := f.wait(second)
	if end.State != model.StateDone || end.Machine != "m2" || end.Retries != 0 || f.count(name) != 1 {
		t.Errorf("the second ended %s on %s (%s), %d retries, ran %d times", end.State, end.Machine, end.Reason, end.Retries, f.count(name))
	}

	// Nowhere to go.
	f.must(f.takt("machine", "set", "m2", "--jobs", "off"))
	for _, policy := range []string{model.RerunBeforeStart, model.RerunAlways} {
		r := f.startRun("nowhere-"+policy, "--rerun", policy)
		code, text := r.exit(), r.err.String()
		if code != 75 || !strings.Contains(text, "m1") || !strings.Contains(text, "of its disk free") {
			t.Errorf("%s: exit %d: %s", policy, code, text)
		}
		if policy == model.RerunBeforeStart && !strings.Contains(text, neverWill) {
			t.Errorf("it doesn't say that the job never runs: %s", text)
		}
	}

	// Room again.
	_ = os.Remove(filler)
	_ = os.Remove(big)
	if end := f.wait(f.submit(f.hit("again"), "--name", "again")); end.State != model.StateDone || end.Machine != "m1" {
		t.Errorf("with room again it ended %s on %s (%s)", end.State, end.Machine, end.Reason)
	}
	if n := f.count("nowhere-before-start"); n != 0 {
		t.Errorf("a job given up on ran %d times", n)
	}
}

// onSmallDisk puts everything of the machine name, which is added after it,
// on a disk of its own of that size.
func (f *fleet) onSmallDisk(name, size string) string {
	f.t.Helper()
	img, at := filepath.Join(f.dir, "disk.dmg"), filepath.Join(f.dir, name)
	if err := os.MkdirAll(at, 0o755); err != nil {
		f.t.Fatal(err)
	}
	for _, args := range [][]string{
		{"create", "-quiet", "-size", size, "-fs", "APFS", "-volname", filepath.Base(f.dir), img},
		{"attach", "-quiet", "-nobrowse", "-noautoopen", "-mountpoint", at, img},
	} {
		if out, err := exec.Command("hdiutil", args...).CombinedOutput(); err != nil {
			f.t.Skipf("no disk image: %v %s", err, out)
		}
	}
	f.t.Cleanup(func() {
		if m := f.machines[name]; m != nil {
			kill(m.cmd)
		}
		var err error
		for range 20 { // busy until everything of the worker is gone
			if err = exec.Command("hdiutil", "detach", "-quiet", "-force", at).Run(); err == nil {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		f.t.Errorf("detach %s: %v", at, err)
	})
	return at
}

// Jobs that together write more than the disk holds all run: what the ones
// before left goes as soon as the disk is short, and nothing else does.
func TestWhatFinishedJobsLeftMakesRoom(t *testing.T) {
	f := newFleet(t)
	at := f.onSmallDisk("m1", "1g")
	f.addMachine("m1")
	theirs, goOn := filepath.Join(at, "not-takts"), filepath.Join(f.dir, "go-on")
	fill(t, theirs, at, 60)
	had, _ := os.Stat(theirs)

	long := f.submit("echo kept >mine; "+untilThere(goOn)+"; cat mine", "--name", "long", "--mem", "64M")
	f.until("the long job runs", 60*time.Second, func() bool { return f.job(long).State == model.StateRunning })
	run := func(name, cmd string, flags ...string) string {
		t.Helper()
		id := f.submit(cmd, append(flags, "--mem", "64M", "--no-cache", "--name", name)...)
		if j := f.wait(id); j.State != model.StateDone {
			t.Fatalf("%s ended %s, exit %d (%s)", name, j.State, j.ExitCode, j.Reason)
		}
		return id
	}
	for i := range 14 { // of 80 MB each, where about 500 MB fit
		id := run(fmt.Sprintf("junk-%d", i), "echo result >out.txt; dd if=/dev/urandom of=junk bs=1m count=80 2>/dev/null", "--artifact", "out.txt")
		f.must(f.takt("artifacts", id))
		if raw, _ := os.ReadFile(filepath.Join(f.repo, "out.txt")); trim(string(raw)) != "result" {
			t.Fatalf("job %d's result didn't come back: %q", i, raw)
		}
		_ = os.Remove(filepath.Join(f.repo, "out.txt"))
	}

	// Someone else fills the disk, with no job about to start.
	fill(t, filepath.Join(at, "more"), at, 9)
	f.until("the worker made room by itself", 60*time.Second, func() bool {
		var st syscall.Statfs_t
		return syscall.Statfs(at, &st) == nil && st.Bavail*100 >= st.Blocks*12
	})
	run("after", "true")

	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if j := f.wait(long); j.State != model.StateDone || !strings.Contains(f.jobLog(j), "kept") {
		t.Errorf("the job that ran all the while ended %s (%s): %s", j.State, j.Reason, f.jobLog(j))
	}
	if is, err := os.Stat(theirs); err != nil || is.Size() != had.Size() {
		t.Errorf("a file that isn't Takt's changed: %v", err)
	}
}

// On a short disk each job makes room first; its output says nothing of it.
func TestAShortDiskAddsNothingToAJobsOutput(t *testing.T) {
	f := newFleet(t)
	at := f.onSmallDisk("m1", "1g")
	f.addMachine("m1")
	fill(t, filepath.Join(at, "not-takts"), at, 13)
	for i := range 4 {
		out, errOut, code := f.takt("run", "--cores", "1", "--mem", "64M", "--no-cache", "--isolation", "native", "--feature", hostFeature(), "--", "echo hello")
		if code != 0 || out != "hello\n" {
			t.Errorf("job %d: exit %d, stdout %q\nstderr: %s", i, code, out, errOut)
		}
	}
	if !strings.Contains(f.tail(), "takt: removed the checkout of job ") {
		t.Errorf("the worker's log says nothing of what it removed:\n%s", f.tail())
	}
}

// fill writes path until pct percent of the disk at dir are free.
func fill(t *testing.T, path, dir string, pct uint64) {
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Error(err)
		return
	}
	defer out.Close()
	for block := make([]byte, 4<<20); ; {
		var st syscall.Statfs_t
		if err := syscall.Statfs(dir, &st); err != nil || st.Bavail*100 < st.Blocks*pct {
			return
		}
		if _, err := out.Write(block); err != nil {
			return
		}
		_ = out.Sync()
	}
}
