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

var lowJobs struct {
	sync.Mutex
	on, watched bool
}

// setJobsLow lowers every process of the jobs that run natively here, or
// gives them their normal priority back, and while on keeps at it.
func setJobsLow(on bool) lowTally {
	lowJobs.Lock()
	defer lowJobs.Unlock()
	lowJobs.on = on
	t := changePriority(on, true)
	if on && !lowJobs.watched {
		lowJobs.watched = true
		go keepJobsLow()
	}
	return t
}

func keepJobsLow() {
	for {
		time.Sleep(lowerEvery)
		lowJobs.Lock()
		if !lowJobs.on {
			lowJobs.watched = false
			lowJobs.Unlock()
			return
		}
		changePriority(true, false)
		lowJobs.Unlock()
	}
}

// changePriority goes over the processes of each job that has a record of
// them (leftovers), until a round finds none left to change: a job may start
// more meanwhile. thorough also searches for those only their mark ties to
// their job.
func changePriority(on, thorough bool) (t lowTally) {
	records, _ := filepath.Glob(filepath.Join(filepath.Dir(JobRuntimeDir("x", 0)), "*", leftFile))
	for _, record := range records {
		j := openLeft(filepath.Dir(record))
		if j == nil {
			continue
		}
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
	return t
}

// startLow gives pid, the first process of a job that just started and has
// its record, Interactive mode's priority. The mode may change meanwhile:
// the worker goes by the record, so whichever comes last has it right.
func startLow(pid int, sent bool) {
	if !lowsProcesses() || !startsLow(sent) {
		return
	}
	_ = setLow(pid, true)
	if !startsLow(sent) {
		changePriority(false, true)
	}
}
