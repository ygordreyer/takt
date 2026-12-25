//go:build !windows

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/filelock"
)

func TestUnusedMemoryOfAMac(t *testing.T) {
	const stat = `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                                   333504.
Pages active:                                 694707.
Pages inactive:                               605269.
Pages wired down:                             926505.
Pages purgeable:                                5499.
"Translation faults":                   119454568504.
File-backed pages:                            519665.
Anonymous pages:                              867843.
Pages stored in compressor:                  1593243.
Pages occupied by compressor:                 438400.
`
	if want := (333504 + 5499 + 519665) * 16 / 1024; unusedMB(stat) != want {
		t.Errorf("%d MB, want %d", unusedMB(stat), want)
	}
	if got := unusedMB("nothing"); got != 0 {
		t.Errorf("%d MB from no statistics", got)
	}
}

// fakeMemory has every look at the machine read m, by a clock that moves a
// look on each time, and marks a job that ends in m.
func fakeMemory(t *testing.T, m *machineMemory) (now *time.Time) {
	read, clock, mark := readMachineMemory, growthClock, markEnding
	t.Cleanup(func() { readMachineMemory, growthClock, markEnding = read, clock, mark })
	t.Setenv("HOME", t.TempDir()) // the lock is there
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	readMachineMemory = func() machineMemory {
		c := *m
		c.jobs = slices.Clone(m.jobs)
		return c
	}
	growthClock = func() time.Time { at = at.Add(lookEvery); return at }
	markEnding = func(key string) {
		m.lastEnd = at
		for i := range m.jobs {
			if m.jobs[i].key == key {
				m.jobs[i].ending = at
			}
		}
	}
	return &at
}

func growthJob(id string, promiseMB int) memGrowth {
	return growthOf(ExecRequest{JobID: id, MemMB: promiseMB, MemLimitMB: 40000, MemKeepMB: 16000, MemSafetyMB: 4000})
}

func TestGrowthStopsOnlyPastThePromiseWithNoRoomLeft(t *testing.T) {
	var m machineMemory
	fakeMemory(t, &m)
	with := func(promiseMB, useMB int) []growingJob {
		return []growingJob{{key: "other-r0", promiseMB: promiseMB, useMB: useMB}}
	}
	for name, c := range map[string]struct {
		used int
		m    machineMemory
		stop bool
	}{
		"within its promise":              {900, machineMemory{totalMB: 48000, freeMB: 100}, false},
		"the reserve is in use already":   {2000, machineMemory{totalMB: 48000, freeMB: 5000}, false},
		"into the margin":                 {2000, machineMemory{totalMB: 48000, freeMB: 3900}, true},
		"into the reserve of idle people": {36000, machineMemory{totalMB: 48000, freeMB: 7000}, true},
		"jobs don't fill the reserve":     {22000, machineMemory{totalMB: 48000, freeMB: 10000, jobs: with(11000, 11000)}, true},
		"into what another was promised":  {2000, machineMemory{totalMB: 48000, freeMB: 9000, jobs: with(6000, 0)}, true},
		"commit is short":                 {2000, machineMemory{totalMB: 128000, freeMB: 60000, commitMB: 3000}, true},
		"commit needs only the margin":    {2000, machineMemory{totalMB: 128000, freeMB: 60000, commitMB: 5000}, false},
		"nothing measured":                {2000, machineMemory{}, false},
	} {
		m = c.m
		if _, stop := growthJob("a", 1000).outOfRoom(c.used); stop != c.stop {
			t.Errorf("%s: stop %v", name, stop)
		}
	}
	if growthOf(ExecRequest{MemMB: 1000, MemSafetyMB: 500}) != (memGrowth{}) {
		t.Error("a job with no limit of its own is watched")
	}
}

func TestGrowthStopsUnderLastingPressure(t *testing.T) {
	m := machineMemory{totalMB: 48000, freeMB: 9000, pressure: "warn"}
	now := fakeMemory(t, &m)
	g := growthJob("a", 1000)
	if _, stop := g.outOfRoom(2000); stop {
		t.Fatal("stopped at the first reading")
	}
	*now = now.Add(shortFor)
	if _, stop := g.outOfRoom(2000); !stop {
		t.Fatal("ran on under pressure")
	}
	m.pressure = ""
	if _, stop := g.outOfRoom(2000); stop || !g.seen.shortSince.IsZero() {
		t.Fatal("pressure that passed still counts")
	}
}

// growthRunners are the runners of m's jobs, each with its own memory.
func growthRunners(m *machineMemory) (look func() (ended []string)) {
	g := map[string]memGrowth{}
	for _, j := range m.jobs {
		g[j.key] = growthJob(strings.TrimSuffix(j.key, "-r0"), j.promiseMB)
	}
	return func() (ended []string) {
		for _, j := range slices.Clone(m.jobs) {
			if j.ending.IsZero() {
				if _, stop := g[j.key].outOfRoom(j.useMB); stop {
					ended = append(ended, j.key)
				}
			}
		}
		return ended
	}
}

func TestOneJobAtATimeEndsForWantOfRoom(t *testing.T) {
	early := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	job := func(id string, useMB int, started time.Time) growingJob {
		return growingJob{key: id + "-r0", promiseMB: 2000, useMB: useMB, mayGrow: true, started: started}
	}
	for name, c := range map[string]struct {
		jobs  []growingJob
		first string
	}{
		"the one furthest past its promise": {[]growingJob{job("a", 3000, early), job("b", 9000, early), job("c", 5000, early.Add(time.Hour))}, "b-r0"},
		"of equals the one started last":    {[]growingJob{job("a", 5000, early.Add(time.Minute)), job("b", 5000, early)}, "a-r0"},
		"then by id":                        {[]growingJob{job("a", 5000, early), job("b", 5000, early)}, "b-r0"},
		"never one within its promise":      {[]growingJob{{key: "a-r0", promiseMB: 30000, useMB: 20000, mayGrow: true}, job("b", 2100, early)}, "b-r0"},
	} {
		t.Run(name, func(t *testing.T) {
			m := machineMemory{totalMB: 48000, freeMB: 3000, measured: true, jobs: c.jobs}
			fakeMemory(t, &m)
			look := growthRunners(&m)
			for range 4 { // it takes two seconds to end, and nobody else does meanwhile
				if ended := look(); len(ended) > 0 && !slices.Equal(ended, []string{c.first}) {
					t.Fatalf("ended %v, want only %s", ended, c.first)
				}
			}
			for i, j := range m.jobs {
				if j.ending.IsZero() == (j.key == c.first) {
					t.Fatalf("jobs %+v, want only %s ended", m.jobs, c.first)
				}
				if j.key == c.first {
					m.freeMB, m.jobs[i].useMB = m.freeMB+j.useMB, 0
				}
			}
			if name == "never one within its promise" {
				m.freeMB = 60000 // the other's promise fits again
			}
			for range 40 {
				if ended := look(); ended != nil {
					t.Fatalf("%v ended with room again", ended)
				}
			}
		})
	}
}

// Still short once the first is gone, the next one goes at once; one that
// hangs, before or while it ends, holds the next one up for endWithin only.
func TestAHangingJobDoesntKeepTheMachineShort(t *testing.T) {
	start := func(t *testing.T) (*machineMemory, *time.Time, memGrowth, memGrowth) {
		m := &machineMemory{totalMB: 48000, freeMB: 1000, measured: true, jobs: []growingJob{
			{key: "big-r0", promiseMB: 2000, useMB: 9000, mayGrow: true}, {key: "small-r0", promiseMB: 2000, useMB: 4000, mayGrow: true}}}
		now := fakeMemory(t, m)
		return m, now, growthJob("big", 2000), growthJob("small", 2000)
	}
	stops := func(g memGrowth, useMB int) bool { _, stop := g.outOfRoom(useMB); return stop }
	t.Run("gone and still short", func(t *testing.T) {
		m, _, big, small := start(t)
		if stops(small, 4000) || !stops(big, 9000) || stops(small, 4000) {
			t.Fatal("not only the big one")
		}
		m.jobs[0].useMB = 0
		if stops(small, 4000) {
			t.Fatal("the big one is gone, but the system may still be freeing its memory")
		}
		m.freeMB = 3000
		if !stops(small, 4000) {
			t.Fatal("the machine stays short")
		}
	})
	t.Run("hangs while it ends", func(t *testing.T) {
		_, now, big, small := start(t)
		if !stops(big, 9000) || stops(small, 4000) {
			t.Fatal("not only the big one")
		}
		if *now = now.Add(endWithin - 2*time.Second); stops(small, 4000) {
			t.Fatal("too soon")
		}
		if *now = now.Add(2 * time.Second); !stops(small, 4000) {
			t.Fatal("waits for one that hangs")
		}
	})
	t.Run("its runner hangs", func(t *testing.T) {
		_, now, _, small := start(t)
		if stops(small, 4000) {
			t.Fatal("not its turn")
		}
		if *now = now.Add(endWithin - 2*time.Second); stops(small, 4000) {
			t.Fatal("too soon")
		}
		if *now = now.Add(2 * time.Second); !stops(small, 4000) {
			t.Fatal("waits for one that hangs")
		}
	})
	t.Run("a runner hangs with the lock", func(t *testing.T) {
		_, now, big, _ := start(t)
		unlock, ok := filelock.TryLock(lastEndFile() + ".lock")
		if !ok {
			t.Fatal("no lock")
		}
		defer unlock()
		if stops(big, 9000) {
			t.Fatal("ended beside the one that holds the lock")
		}
		if *now = now.Add(endWithin); !stops(big, 9000) {
			t.Fatal("waits for one that hangs")
		}
	})
}

func TestPressureEndsOneJobAtATime(t *testing.T) {
	m := machineMemory{totalMB: 48000, freeMB: 20000, pressure: "warn", measured: true, jobs: []growingJob{
		{key: "a-r0", promiseMB: 2000, useMB: 4000, mayGrow: true}, {key: "b-r0", promiseMB: 2000, useMB: 9000, mayGrow: true}}}
	now := fakeMemory(t, &m)
	look := growthRunners(&m)
	look()
	*now = now.Add(shortFor)
	if got := append(look(), look()...); !slices.Equal(got, []string{"b-r0"}) {
		t.Fatalf("ended %v, want b", got)
	}
	m.jobs[1].useMB = 0
	if got := look(); got != nil {
		t.Fatalf("%v ended before the system had time to notice", got)
	}
	*now = now.Add(shortFor)
	if got := look(); !slices.Equal(got, []string{"a-r0"}) {
		t.Fatalf("ended %v under pressure that lasts, want a", got)
	}
}

// Every job is measured as its own runner measures it: macOS compresses a
// job's memory once it is short, and its resident size then says little.
func TestTheMachineReadingCountsCompressedMemory(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS compresses memory")
	}
	t.Setenv("HOME", t.TempDir())
	runner := exec.Command("sh", "-c", "sleep 30 & wait")
	runner.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-runner.Process.Pid, syscall.SIGKILL); _ = runner.Wait() })
	dir := JobRuntimeDir("squeezed", 0)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(ExecRequest{JobID: "squeezed", MemMB: 300, MemLimitMB: 4000, MemSafetyMB: 500})
	for name, b := range map[string][]byte{"req.json": req, "pid": []byte(strconv.Itoa(runner.Process.Pid))} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	was := capProcsMemKB
	t.Cleanup(func() { capProcsMemKB = was })
	capProcsMemKB = func(pids []int) map[int]int64 {
		out := map[int]int64{}
		for _, p := range pids {
			out[p] = 900 << 10
		}
		return out
	}
	for range 50 { // until the runner has started its command
		if m := readMachineMemory(); m.measured && len(m.jobs) == 1 && m.jobs[0].useMB == 900 && m.jobs[0].mayGrow {
			_ = syscall.Kill(-runner.Process.Pid, syscall.SIGKILL)
			_ = runner.Wait()
			if left := readMachineMemory().jobs; len(left) != 0 {
				t.Errorf("a killed runner still holds its promise: %+v", left)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%+v, want one job of 900 MB, without its runner", readMachineMemory().jobs)
}

// Two real jobs past their promise on a machine that has room for one: perl
// holds the string twice, so they take 400 and 600 MB.
func TestOneOfTwoNativeJobsEndsForWantOfRoom(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Linux jobs are held by their scope")
	}
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("no perl")
	}
	t.Setenv("HOME", t.TempDir())
	was := readMachineMemory
	t.Cleanup(func() { readMachineMemory = was })
	keys := []string{AttemptKey("one", 0), AttemptKey("two", 0)}
	readMachineMemory = func() machineMemory {
		m := machineMemory{totalMB: 1500, freeMB: 1500, measured: true, lastEnd: modTime(lastEndFile())}
		procs, _ := exec.Command("ps", "-A", "-o", "rss=,command=").Output()
		for _, key := range keys {
			j := growingJob{key: key, promiseMB: 50, mayGrow: true, ending: modTime(filepath.Join(filepath.Dir(JobRuntimeDir("job", 0)), key, endingMark))}
			for _, line := range strings.Split(string(procs), "\n") {
				f := strings.Fields(line)
				if len(f) > 1 && filepath.Base(f[1]) == "perl" && f[len(f)-1] == key {
					kb, _ := strconv.Atoi(f[0])
					j.useMB += kb >> 10
				}
			}
			m.freeMB -= j.useMB
			m.jobs = append(m.jobs, j)
		}
		return m
	}
	res := make([]ExecResult, 2)
	var wg sync.WaitGroup
	for i, mb := range []int{200, 300} {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(JobRuntimeDir("job", 0)), keys[i]), 0o700); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			var out bytes.Buffer
			res[i] = Exec(ctx, ExecRequest{JobID: strings.TrimSuffix(keys[i], "-r0"), Command: fmt.Sprintf(`perl -e '$x = "a" x %d; sleep 8' %s`, mb<<20, keys[i]), WorkDir: t.TempDir(), Env: os.Environ(), MemMB: 50, MemLimitMB: 1500, MemSafetyMB: 600}, &out)
		})
	}
	wg.Wait()
	if res[0].ExitCode != 0 || res[1].ExitCode != 137 || !IsCapHit(res[1].FailReason) {
		t.Errorf("exit %d and %d (%q), want 0 for the smaller one and 137 for the larger", res[0].ExitCode, res[1].ExitCode, res[1].FailReason)
	}
}

// A native job may grow past its promise while the machine has room, and is
// stopped, as a cap hit at what it used, once it has none.
func TestNativeJobGrowsPastItsPromiseWhileThereIsRoom(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Linux jobs are held by their scope")
	}
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("no perl")
	}
	var m machineMemory
	fakeMemory(t, &m)
	run := func(freeMB int) (ExecResult, string) {
		m.freeMB = freeMB
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out bytes.Buffer
		return Exec(ctx, ExecRequest{JobID: "growth", Command: `perl -e '$x = "a" x 200_000_000; sleep 5'`, WorkDir: t.TempDir(), Env: os.Environ(), MemMB: 50, MemLimitMB: 2000, MemSafetyMB: 500}, &out), out.String()
	}
	if res, out := run(5000); res.ExitCode != 0 || res.PeakMemMB < 150 {
		t.Errorf("with room: exit %d, peak %d MB, %s", res.ExitCode, res.PeakMemMB, out)
	}
	res, out := run(400)
	if res.ExitCode != 137 || !IsCapHit(res.FailReason) || res.PeakMemMB < 150 || !strings.Contains(out, "it was promised") {
		t.Errorf("without room: exit %d, peak %d MB, %q, %s", res.ExitCode, res.PeakMemMB, res.FailReason, out)
	}
}
