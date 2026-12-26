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

// lowOf is how many of all of the job's processes are low.
func lowOf(j *leftJob) (low, all int) {
	job := openLeft(j.dir)
	if job == nil {
		return 0, 0
	}
	procs, _ := job.look(true)
	for _, p := range procs {
		if isLow(p.pid) {
			low++
		}
	}
	return low, len(procs)
}

// untilAll waits until all of the job's processes are low, or none is, and
// have been for longer than macOS takes to lose a change.
func untilAll(t *testing.T, j *leftJob, on bool) {
	t.Helper()
	since := time.Now()
	for end := time.Now().Add(time.Minute); time.Since(since) < time.Second; time.Sleep(20 * time.Millisecond) {
		low, all := lowOf(j)
		if all == 0 || on && low != all || !on && low != 0 {
			since = time.Now()
		}
		if time.Now().After(end) {
			t.Fatalf("on %v: %d of the job's %d processes are low", on, low, all)
		}
	}
}

// A job that starts in Interactive mode is low from the start and stays so,
// though its worker hasn't heard of the mode, and on macOS comes back.
func TestAJobStartsLowInInteractiveMode(t *testing.T) {
	j := startLeftJob(t, ExecRequest{Command: "sleep 300", MemMB: 256, Interactive: true})
	t.Cleanup(func() { endJob(j) })
	untilAll(t, j, true)
	if runtime.GOOS == "darwin" {
		if err := saveInteractiveState(false, 0); err != nil { // as the worker does first
			t.Fatal(err)
		}
		if got := setJobsLow(false); got.jobs != 1 || got.failed != 0 {
			t.Fatalf("off: %+v", got)
		}
		untilAll(t, j, false)
	}
}

// macOS loses a change made while a process replaces its program. Here the
// test undoes it: a job that starts low is low again though its worker never
// heard of the mode, also later, and one that got its priority back keeps it.
func TestAChangeThatIsLostIsMadeAgain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS loses a change")
	}
	undo := func(j *leftJob, low bool) {
		t.Helper()
		procs, _ := openLeft(j.dir).look(true)
		for _, p := range procs {
			if err := setLow(p.pid, !low); err != nil || isLow(p.pid) == low {
				t.Fatalf("couldn't undo it: %v", err)
			}
		}
	}
	j := startLeftJob(t, ExecRequest{Command: "sleep 300", MemMB: 256, Interactive: true})
	t.Cleanup(func() { endJob(j) })
	untilAll(t, j, true)
	undo(j, true)
	untilAll(t, j, true)
	time.Sleep(7 * time.Second) // past the quick looks
	undo(j, true)
	untilAll(t, j, true)

	if err := saveInteractiveState(false, 0); err != nil { // as the worker does first
		t.Fatal(err)
	}
	time.Sleep(lowerEvery + time.Second) // the runner heard, and leaves it to the worker
	if low, _ := lowOf(j); low > 0 {
		t.Fatal("the runner didn't give the priority back")
	}
	undo(j, false)
	setJobsLow(false)
	undo(j, false)
	untilAll(t, j, false)
}
