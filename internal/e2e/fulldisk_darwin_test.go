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
	img, at := filepath.Join(f.dir, "disk.dmg"), filepath.Join(f.dir, "m1")
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"create", "-quiet", "-size", "1g", "-fs", "APFS", "-volname", filepath.Base(f.dir), img},
		{"attach", "-quiet", "-nobrowse", "-noautoopen", "-mountpoint", at, img},
	} {
		if out, err := exec.Command("hdiutil", args...).CombinedOutput(); err != nil {
			t.Skipf("no disk image: %v %s", err, out)
		}
	}
	t.Cleanup(func() {
		kill(f.machines["m1"].cmd)
		var err error
		for range 20 { // busy until everything of the worker is gone
			if err = exec.Command("hdiutil", "detach", "-quiet", "-force", at).Run(); err == nil {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Errorf("detach %s: %v", at, err)
	})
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
