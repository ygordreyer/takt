//go:build !windows

package worker

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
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

func fakeMemory(t *testing.T, m *machineMemory) {
	was := readMachineMemory
	t.Cleanup(func() { readMachineMemory = was })
	readMachineMemory = func(string) machineMemory { return *m }
}

func TestGrowthStopsOnlyPastThePromiseWithNoRoomLeft(t *testing.T) {
	var m machineMemory
	fakeMemory(t, &m)
	for name, c := range map[string]struct {
		used int
		m    machineMemory
		stop bool
	}{
		"within its promise":              {900, machineMemory{totalMB: 48000, freeMB: 100}, false},
		"the reserve is in use already":   {2000, machineMemory{totalMB: 48000, freeMB: 5000}, false},
		"into the margin":                 {2000, machineMemory{totalMB: 48000, freeMB: 3900}, true},
		"into the reserve of idle people": {36000, machineMemory{totalMB: 48000, freeMB: 7000}, true},
		"jobs don't fill the reserve":     {22000, machineMemory{totalMB: 48000, freeMB: 10000, othersMB: 11000}, true},
		"into what another was promised":  {2000, machineMemory{totalMB: 48000, freeMB: 9000, othersOpenMB: 6000}, true},
		"commit is short":                 {2000, machineMemory{totalMB: 128000, freeMB: 60000, commitMB: 3000}, true},
		"commit needs only the margin":    {2000, machineMemory{totalMB: 128000, freeMB: 60000, commitMB: 5000}, false},
		"nothing measured":                {2000, machineMemory{}, false},
	} {
		m = c.m
		g := growthOf(ExecRequest{MemMB: 1000, MemLimitMB: 40000, MemKeepMB: 16000, MemSafetyMB: 4000})
		if _, stop := g.outOfRoom(c.used); stop != c.stop {
			t.Errorf("%s: stop %v", name, stop)
		}
	}
	if growthOf(ExecRequest{MemMB: 1000, MemSafetyMB: 500}) != (memGrowth{}) {
		t.Error("a job with no limit of its own is watched")
	}
}

func TestGrowthStopsUnderLastingPressure(t *testing.T) {
	m := machineMemory{totalMB: 48000, freeMB: 9000, pressure: "warn"}
	fakeMemory(t, &m)
	g := growthOf(ExecRequest{MemMB: 1000, MemLimitMB: 40000, MemKeepMB: 16000, MemSafetyMB: 4000})
	if _, stop := g.outOfRoom(2000); stop {
		t.Fatal("stopped at the first reading")
	}
	*g.shortSince = g.shortSince.Add(-shortFor)
	if _, stop := g.outOfRoom(2000); !stop {
		t.Fatal("ran on under pressure")
	}
	m.pressure = ""
	if _, stop := g.outOfRoom(2000); stop || !g.shortSince.IsZero() {
		t.Fatal("pressure that passed still counts")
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
