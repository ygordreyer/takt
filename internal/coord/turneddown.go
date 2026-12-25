package coord

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/worker"
)

// turnedDown sends a job back to the queue that m's worker didn't start, for
// a reason of m's own. The worker made sure that nothing of the attempt
// starts any more, so the job may run elsewhere under any rerun policy.
// note records on the job, under c.mu, what keeps it off m.
func (c *Coordinator) turnedDown(j model.Job, m model.Machine, why string, logFile io.Writer, note func(*model.Job)) {
	c.mu.Lock()
	cur, ok, _ := c.store.GetJob(j.ID)
	if !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		c.mu.Unlock()
		return
	}
	if cur.LaunchUsed() {
		l := *cur.Launch
		l.Void = true
		cur.Launch = &l
	}
	note(&cur)
	backToQueue(&cur)
	cur.Reason = why
	err := c.store.SaveJobDurably(cur)
	c.mu.Unlock()
	if err != nil {
		c.handleInfraFailure(j, m, "record that it didn't start: "+err.Error(), 0)
		return
	}
	_, _ = fmt.Fprintln(logFile, "takt: "+why)
	fmt.Fprintf(os.Stderr, "takt: job %s: %s\n", j.ID, why)
	c.triggerTick()
}

// noRoom sends a job back to the queue that found m's disk too full. m gets
// no other job until a probe finds room there.
func (c *Coordinator) noRoom(j model.Job, m model.Machine, res worker.ExecResult, logFile io.Writer) {
	host := c.hostOf(m)
	reason := strings.TrimPrefix(strings.TrimPrefix(res.InfraError, worker.LaunchVoid), ": ")
	why := fmt.Sprintf("%s has no room on its disk, so the job didn't start there: %s", host.Name, reason)
	c.turnedDown(j, m, why, logFile, func(cur *model.Job) {
		stored, ok, _ := c.store.GetMachine(host.Name)
		if ok {
			stored.WorkDisk = res.NoRoom
		}
		if !ok || !stored.DiskFull(paths.MinFreePercent) {
			// Another disk than the one probes read, such as a VM's.
			cur.TriedMachines, cur.TriedAt = append(cur.TriedMachines, host.Name), time.Now()
			return
		}
		_ = c.store.UpsertMachine(stored)
	})
}
