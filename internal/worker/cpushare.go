package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// How long the busy process goes on: until it used shareCPU of processor
// time, or for shareWall. One that nothing holds up after its first
// shareQuick stops there, so an idle machine spends a hundredth of one core
// on it.
const (
	shareQuick = 100 * time.Millisecond
	shareCPU   = 400 * time.Millisecond
	shareWall  = time.Second
)

// measureShare runs the busy process at the priority jobs get.
func measureShare(ctx context.Context, interactive bool) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	out, err := runShare(ctx, exe, interactive)
	if err != nil {
		return 0, err
	}
	share, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("cpu-share said %q", out)
	}
	return share, nil
}

func runCPUShare(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: takt worker cpu-share jobs|interactive")
		return 2
	}
	if err := yieldLikeAJob(args[0] == "interactive"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(keepBusy(time.Now, cpuTime))
	return 0
}

// keepBusy returns the percent of a processor it got.
func keepBusy(now func() time.Time, used func() time.Duration) int {
	began, before := now(), used()
	for {
		wall, cpu := now().Sub(began), used()-before
		if cpu < shareCPU && wall < shareWall && !(cpu >= shareQuick && cpu*100 >= wall*95) {
			for i := range 10_000 { // a program computes more than it asks the system
				busyWork ^= i * busyWork
			}
			continue
		}
		return int(min(100*cpu/max(wall, 1), 100))
	}
}

var (
	busyWork  = 1
	sayMadeUp sync.Once
)

// madeUpLoadEnv has a worker under test say how much of a processor other
// work leaves its jobs, in place of what it measured: several workers of a
// test share one real computer. It names the worker, so that one started
// where a test's environment was left over doesn't take it for its own, and
// a system install never looks:
//
//	TAKT_TEST_CPU_SHARE=m1=15,m2=100   percent of a processor
//	TAKT_TEST_CPU_SHARE=m1=/tmp/x/m1   the file that holds it, read each time
const madeUpLoadEnv = "TAKT_TEST_CPU_SHARE"

func madeUpLoad(name string, c *model.CPUCheck) *model.CPUCheck {
	share, ok := madeUpShare(os.Getenv(madeUpLoadEnv), name)
	if !ok || c == nil {
		return c
	}
	if _, system := paths.SystemInstall(); system {
		return c
	}
	sayMadeUp.Do(func() {
		fmt.Fprintf(os.Stderr, "takt worker: %s is set: this worker makes up how busy its processors are, for a test\n", madeUpLoadEnv)
	})
	c.SharePct, c.Overloaded, c.Old = &share, share < cpuShareLow, false
	return c
}

func madeUpShare(setting, name string) (int, bool) {
	for one := range strings.SplitSeq(setting, ",") {
		who, value, _ := strings.Cut(one, "=")
		if name == "" || who != name {
			continue
		}
		if filepath.IsAbs(value) {
			raw, _ := os.ReadFile(value)
			value = strings.TrimSpace(string(raw))
		}
		share, err := strconv.Atoi(value)
		return share, err == nil && share >= 0 && share <= 100
	}
	return 0, false
}
