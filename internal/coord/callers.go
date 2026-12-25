package coord

import (
	"context"
	"time"

	"takt.now/takt/internal/model"
)

// The coordinator sees a takt run on its own machine end, and ends its job.
// One on another computer can be killed, sleep or lose its network without
// a word, so its job lives on a lease, which someone waiting for the job
// keeps up. A detached job needs nobody.

const (
	// callerLease is how long a job goes on with nobody waiting for it.
	callerLease = 60 * time.Second
	// callerRound is how often a waiting takt run on another computer asks
	// again. A connection that is only open proves nothing: a computer that
	// lost its power never closes its own.
	callerRound = 5 * time.Second
	// callerAnswer bounds one such question, so that a connection the
	// network forgot is replaced well within the lease.
	callerAnswer = callerRound + 15*time.Second
)

// silentCallersLocked are those of jobs that nobody has waited for during a
// whole lease. The time counts from when this coordinator first saw a job
// alone, so a restart gives every caller the whole lease again.
func (c *Coordinator) silentCallersLocked(jobs ...[]model.Job) map[string]bool {
	now := time.Now()
	since, silent := map[string]time.Time{}, map[string]bool{}
	for _, js := range jobs {
		for _, j := range js {
			if j.Detached || j.SubmitterPID > 0 || len(c.waiters[j.ID]) > 0 {
				continue
			}
			t, seen := c.aloneSince[j.ID]
			if !seen {
				t = now
			}
			since[j.ID] = t
			silent[j.ID] = now.Sub(t) >= callerLease
		}
	}
	c.aloneSince = since
	return silent
}

// endSilentLocked ends job j, whose caller is gone, and reports whether it
// did. One that may run any number of times and is on a machine finishes,
// and so does one whose run others share.
func (c *Coordinator) endSilentLocked(j model.Job) bool {
	j, ok, err := c.store.GetJob(j.ID) // ending another job may have changed it
	if err != nil || !ok || j.State.Terminal() {
		return true
	}
	run := j
	if j.AttachedTo != "" {
		if orig, ok, _ := c.store.GetJob(j.AttachedTo); ok {
			run = orig
		}
	}
	unstarted := run.State == model.StateQueued && !sharedRunUsed(run)
	if j.State == model.StateRunning {
		if !j.RunsOnce() || len(c.attachedToLocked(j.ID)) > 0 {
			return false
		}
		unstarted = c.refuseStartLocked(&j)
	}
	if unstarted && j.RunsOnce() {
		return c.withdrawLocked(j, ReasonCallerGone) == nil
	}
	return c.cancelJobLocked(j, ReasonCallerGone, "cancelled") == nil
}

// waitRound is Wait, which with a round answers after that time with the
// job as it is then.
func (c *Coordinator) waitRound(ctx context.Context, jobID, round string) (model.Job, error) {
	d, err := time.ParseDuration(round)
	if err != nil {
		return c.Wait(ctx, jobID)
	}
	roundCtx, cancel := context.WithTimeout(ctx, min(max(d, time.Second), time.Minute))
	defer cancel()
	j, err := c.Wait(roundCtx, jobID)
	if err != nil && roundCtx.Err() != nil && ctx.Err() == nil {
		if cur, ok, serr := c.store.GetJob(jobID); serr == nil && ok {
			return cur, nil
		}
	}
	return j, err
}

// waitOnce asks for job id's end once. A client on another computer gets
// the job as it is after a round, and goes on asking.
func (c *Client) waitOnce(ctx context.Context, id string) (j model.Job, again bool, err error) {
	path := "/jobs/" + id + "/wait"
	if !c.Remote() {
		err = c.doJSON(ctx, "GET", path, nil, &j)
		return j, err != nil && isTransientCoordError(err), err
	}
	askCtx, cancel := context.WithTimeout(ctx, callerAnswer)
	defer cancel()
	err = c.doJSON(askCtx, "GET", path+"?round="+callerRound.String(), nil, &j)
	if err != nil {
		return j, askCtx.Err() != nil || isTransientCoordError(err), err
	}
	return j, !j.State.Terminal(), nil
}
