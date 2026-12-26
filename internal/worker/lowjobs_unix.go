//go:build !windows

package worker

import (
	"errors"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// lowerEvery is how often jobs are looked at again while Interactive mode is
// on. What a lowered process starts is low from the start; this finds what
// one started in the moment before.
const lowerEvery = 2 * time.Second

// lookAgain is when, after a change, the processes it was for are looked at
// again. macOS loses a change made while a process replaces its program (the
// new one gets the state copied before), so one that took may be undone a
// moment later. Once a program runs, the ones that follow it keep the state.
var lookAgain = []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond, 3200 * time.Millisecond}

func untilLook(i int) time.Duration {
	if i < len(lookAgain) {
		return lookAgain[i]
	}
	return lowerEvery
}

var lowJobs struct {
	sync.Mutex
	on     bool
	change int // counts the calls of setJobsLow
}

// setJobsLow lowers every process of the jobs that run natively here, or
// gives them their normal priority back, and keeps at it: while on, or until
// what was given back stays so.
func setJobsLow(on bool) lowTally {
	lowJobs.Lock()
	defer lowJobs.Unlock()
	lowJobs.on = on
	lowJobs.change++
	t := changePriority(on, true)
	if on || t.changed > 0 {
		go keepPriority(lowJobs.change)
	}
	return t
}

// keepPriority goes on with one change until the next.
func keepPriority(change int) {
	for i := 0; ; i++ {
		time.Sleep(untilLook(i))
		lowJobs.Lock()
		if lowJobs.change != change || !lowJobs.on && i >= len(lookAgain) {
			lowJobs.Unlock()
			return
		}
		changePriority(lowJobs.on, false)
		lowJobs.Unlock()
	}
}

// changePriority goes over the processes of each job that has a record of
// them (leftovers).
func changePriority(on, thorough bool) (t lowTally) {
	records, _ := filepath.Glob(filepath.Join(filepath.Dir(JobRuntimeDir("x", 0)), "*", leftFile))
	for _, record := range records {
		if j := openLeft(filepath.Dir(record)); j != nil {
			j.changePriority(on, thorough, &t)
		}
	}
	return t
}

// changePriority changes j's processes until a round finds none left to
// change: a job may start more meanwhile. thorough also searches for those
// only their mark ties to their job.
func (j *leftovers) changePriority(on, thorough bool, t *lowTally) {
	is, failed := 0, 0
	for round, again := 0, true; again && round < 10; round++ {
		procs, ok := j.look(thorough && round < 2)
		if !ok {
			break
		}
		again, is, failed = false, 0, 0
		for _, p := range procs {
			if isLow(p.pid) == on {
				is++
				continue
			}
			if now, ok := readProc(p.pid); !ok || now.procID != p.procID {
				continue
			}
			switch err := setLow(p.pid, on); {
			case err == nil:
				is++
				t.changed++
				again = true
			case !errors.Is(err, syscall.ESRCH):
				failed++
				t.err = err
			}
		}
	}
	t.failed += failed
	if is > 0 && failed == 0 {
		t.jobs++
	}
}

// startLow gives a job that just started, its first process pid, Interactive
// mode's priority, and sees to it that it stays until stop is called or the
// worker does (keepPriority), which it can't before it heard of the mode.
// The mode may change meanwhile: both go by the record.
func (j *leftovers) startLow(pid int, sent bool) (stop func()) {
	if !lowsProcesses() || !startsLow(sent) {
		return func() {}
	}
	_ = setLow(pid, true)
	over := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			if _, _, heard := storedInteractive(); heard && i >= len(lookAgain) {
				return
			}
			select {
			case <-over:
				return
			case <-time.After(untilLook(i)):
			}
			for on := startsLow(sent); ; on = !on {
				j.changePriority(on, false, &lowTally{})
				if startsLow(sent) == on {
					break
				}
			}
		}
	}()
	return func() { close(over) }
}
