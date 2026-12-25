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
	if got := unusedMB(stat, 49152); got != 49152-34800 {
		t.Errorf("%d MB, want %d", got, 49152-34800)
	}
	if got := unusedMB("nothing", 49152); got != 0 {
		t.Errorf("%d MB from no statistics", got)
	}
}

func TestGrowthStopsOnlyPastThePromiseOnAFullMachine(t *testing.T) {
	was := machineFreeMB
	t.Cleanup(func() { machineFreeMB = was })
	g := growthOf(ExecRequest{MemMB: 1000, MemLimitMB: 4000, MemKeepMB: 500})
	for _, c := range []struct {
		used, free int
		stop       bool
	}{{900, 100, false}, {2000, 600, false}, {2000, 499, true}, {2000, 0, false}} {
		machineFreeMB = func() int { return c.free }
		if _, stop := g.outOfRoom(c.used); stop != c.stop {
			t.Errorf("%d MB used with %d free: stop %v", c.used, c.free, stop)
		}
	}
	if growthOf(ExecRequest{MemMB: 1000, MemKeepMB: 500}) != (memGrowth{}) {
		t.Error("a job with no limit of its own is watched")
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
	was := machineFreeMB
	t.Cleanup(func() { machineFreeMB = was })
	run := func(freeMB int) (ExecResult, string) {
		machineFreeMB = func() int { return freeMB }
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out bytes.Buffer
		return Exec(ctx, ExecRequest{JobID: "growth", Command: `perl -e '$x = "a" x 200_000_000; sleep 5'`, WorkDir: t.TempDir(), Env: os.Environ(), MemMB: 50, MemLimitMB: 2000, MemKeepMB: 500}, &out), out.String()
	}
	if res, out := run(5000); res.ExitCode != 0 || res.PeakMemMB < 150 {
		t.Errorf("with room: exit %d, peak %d MB, %s", res.ExitCode, res.PeakMemMB, out)
	}
	res, out := run(400)
	if res.ExitCode != 137 || !IsCapHit(res.FailReason) || res.PeakMemMB < 150 || !strings.Contains(out, "it was promised") {
		t.Errorf("without room: exit %d, peak %d MB, %q, %s", res.ExitCode, res.PeakMemMB, res.FailReason, out)
	}
}
