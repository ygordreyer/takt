//go:build !windows

package worker

import (
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// endJob ends every process j's job still has.
func endJob(j *leftJob) {
	job := openLeft(j.dir)
	if job == nil {
		return
	}
	procs, _ := job.look(true)
	for _, p := range procs {
		if now, ok := readProc(p.pid); ok && now.procID == p.procID {
			_ = syscall.Kill(p.pid, syscall.SIGKILL)
		}
	}
	<-j.ended
}

// Every process of a running job goes low, one that left the job's group
// and environment behind too, and no other. macOS gives all of them their
// priority back; Linux only to a privileged user, and the answer says so.
func TestARunningJobGoesLowAndBack(t *testing.T) {
	for _, way := range []string{"background", "no environment"} {
		t.Run(way, func(t *testing.T) {
			j := startLeftJob(t, ExecRequest{Command: waysToLeave[way] + "; sleep 300", MemMB: 256})
			t.Cleanup(func() { endJob(j) })
			for end := time.Now().Add(2 * time.Minute); j.pid() == 0 || !j.alive(); time.Sleep(50 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the job didn't start what it leaves")
				}
			}
			time.Sleep(time.Second) // it runs under its last name
			if isLow(j.pid()) {
				t.Fatal("low before anything changed")
			}
			got := changePriority(true, true)
			if got.jobs != 1 || got.failed != 0 || !isLow(j.pid()) || isLow(os.Getpid()) {
				t.Fatalf("on: %+v, low %v, the test itself %v", got, isLow(j.pid()), isLow(os.Getpid()))
			}
			got = changePriority(false, true)
			if runtime.GOOS == "linux" && os.Getuid() != 0 {
				if said := strings.Join(got.lines(false), "\n"); !strings.Contains(said, "only a privileged user") {
					t.Fatalf("off: %s", said)
				}
				return
			}
			if got.jobs != 1 || got.failed != 0 || isLow(j.pid()) {
				t.Fatalf("off: %+v, low %v", got, isLow(j.pid()))
			}
		})
	}
}

// A job that starts in Interactive mode is low from the start, what it
// starts included, and on macOS comes back when the mode is turned off.
func TestAJobStartsLowInInteractiveMode(t *testing.T) {
	j := startLeftJob(t, ExecRequest{Command: "sleep 300", MemMB: 256, Interactive: true})
	t.Cleanup(func() { endJob(j) })
	lows := func() (n, all int) {
		job := openLeft(j.dir)
		if job == nil {
			return 0, 0
		}
		procs, _ := job.look(true)
		for _, p := range procs {
			if isLow(p.pid) {
				n++
			}
		}
		return n, len(procs)
	}
	for end := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		n, all := lows()
		if n > 0 && n == all {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d of the job's %d processes are low", n, all)
		}
	}
	if runtime.GOOS == "darwin" {
		if got := changePriority(false, true); got.jobs != 1 || got.failed != 0 {
			t.Fatalf("off: %+v", got)
		}
		if n, all := lows(); n != 0 || all == 0 {
			t.Fatalf("off: %d of the job's %d processes are low", n, all)
		}
	}
}
