package worker

import (
	"fmt"
	"io"
	"time"
)

// A native job promised its memory under the held policy is stopped far
// above the promise (ExecRequest.MemLimitMB), so a first run nobody could
// size may grow. The machine's other jobs and the person at it come first
// though: once it uses more than its promise and the machine has no room
// left (sched/held.go), it is stopped there, and ends as a cap hit at what
// it used.

// memGrowth is how far a job may grow past its promise; the zero value
// watches nothing.
type memGrowth struct {
	jobID                       string
	promiseMB, keepMB, safetyMB int
	shortSince                  *time.Time // when the system began to say memory is short; zero while it doesn't
}

func growthOf(req ExecRequest) memGrowth {
	if req.MemLimitMB <= req.MemMB || req.MemSafetyMB <= 0 {
		return memGrowth{}
	}
	return memGrowth{jobID: req.JobID, promiseMB: req.MemMB, keepMB: req.MemKeepMB, safetyMB: req.MemSafetyMB, shortSince: new(time.Time)}
}

// machineMemory is what a machine has left, as the scheduler counts it.
type machineMemory struct {
	totalMB, freeMB int
	commitMB        int    // what Windows still commits; 0 elsewhere
	pressure        string // Machine.MemPressure
	othersMB        int    // what the other native jobs use
	othersOpenMB    int    // and may still take of their promises
}

// readMachineMemory reads it for the job named jobID; tests replace it.
var readMachineMemory = func(jobID string) machineMemory {
	m := machineMemory{commitMB: probeCommit(), pressure: memPressureNow()}
	m.totalMB, m.freeMB, _ = probeMemory()
	if mb := probeUnused(); mb > 0 {
		m.freeMB = mb
	}
	use, _, _ := nativeJobsUsage()
	attempts, _ := nativeAttempts(func(req ExecRequest) bool { return req.Container == nil && req.JobID != jobID })
	for _, req := range attempts {
		m.othersMB += use[req.JobID]
		m.othersOpenMB += max(req.MemMB-use[req.JobID], 0)
	}
	return m
}

// shortFor is how long the system has to say that memory is short before a
// job past its promise is stopped for it: a moment's shortage passes.
const shortFor = 10 * time.Second

// outOfRoom says whether a job using usedMB must stop for the machine's
// sake, and what the machine has free. It looks at the machine only when
// the job is past its promise.
func (g memGrowth) outOfRoom(usedMB int) (freeMB int, stop bool) {
	if g.promiseMB <= 0 || usedMB <= g.promiseMB {
		return 0, false
	}
	m := readMachineMemory(g.jobID)
	switch {
	case m.pressure == "":
		*g.shortSince = time.Time{}
	case g.shortSince.IsZero():
		*g.shortSince = time.Now()
	case time.Since(*g.shortSince) >= shortFor:
		return m.freeMB, true
	}
	// What the person's programs use counts toward what is kept for them.
	theirs := max(m.totalMB-m.freeMB-m.othersMB-usedMB, 0)
	if m.freeMB > 0 && m.freeMB-m.othersOpenMB < max(g.keepMB-theirs, g.safetyMB) {
		return m.freeMB, true
	}
	return min(m.freeMB, m.commitMB), m.commitMB > 0 && m.commitMB-m.othersOpenMB < g.safetyMB
}

func (g memGrowth) say(out io.Writer, usedMB, freeMB int) {
	if out != nil {
		fmt.Fprintf(out, "\ntakt: this job used %s of the %s it was promised, and this machine has only %s left free: Takt stopped it\n",
			formatMemCap(usedMB), formatMemCap(g.promiseMB), formatMemCap(freeMB))
	}
}

// noRoomResult is res for a job stopped for the machine's sake at usedMB.
func noRoomResult(res ExecResult, usedMB int) ExecResult {
	res.ExitCode, res.InfraError = 137, ""
	res.PeakMemMB = max(res.PeakMemMB, usedMB)
	res.FailReason = capReason(usedMB, "past its promise, and the machine had no more room")
	return res
}

type growthStop struct{ usedMB, freeMB int }

// watchGrowth samples used until done, and reports once when the job must
// stop. A nil channel (nothing to watch) never does.
func watchGrowth(g memGrowth, used func() int, done <-chan struct{}) <-chan growthStop {
	if g.promiseMB <= 0 {
		return nil
	}
	hit := make(chan growthStop, 1)
	go func() {
		t := time.NewTicker(oomPollInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				mb := used()
				if free, stop := g.outOfRoom(mb); stop {
					hit <- growthStop{mb, free}
					return
				}
			}
		}
	}()
	return hit
}
