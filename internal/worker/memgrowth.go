package worker

import (
	"fmt"
	"io"
	"time"
)

// A native job promised its memory under the held policy is stopped far
// above the promise (ExecRequest.MemLimitMB), so a first run nobody could
// size may grow. The machine's other jobs and the person at it come first
// though: once it uses more than its promise while the machine has less
// than MemKeepMB free, it is stopped there, and ends as a cap hit at what
// it used.

// memGrowth is how far a job may grow past its promise; the zero value
// watches nothing.
type memGrowth struct{ promiseMB, keepMB int }

func growthOf(req ExecRequest) memGrowth {
	if req.MemLimitMB <= req.MemMB || req.MemKeepMB <= 0 {
		return memGrowth{}
	}
	return memGrowth{promiseMB: req.MemMB, keepMB: req.MemKeepMB}
}

// machineFreeMB is what the machine has free, as the scheduler counts it
// (sched.heldFreeMB); tests replace it.
var machineFreeMB = func() int {
	total, free, _ := probeMemory()
	for _, mb := range []int{probeCommit(), probeUnused(total)} {
		if mb > 0 {
			free = min(free, mb)
		}
	}
	return free
}

// outOfRoom says whether a job using usedMB must stop for the machine's
// sake, and what the machine has free. It looks at the machine only when
// the job is past its promise.
func (g memGrowth) outOfRoom(usedMB int) (freeMB int, stop bool) {
	if g.promiseMB <= 0 || usedMB <= g.promiseMB {
		return 0, false
	}
	freeMB = machineFreeMB()
	return freeMB, freeMB > 0 && freeMB < g.keepMB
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
