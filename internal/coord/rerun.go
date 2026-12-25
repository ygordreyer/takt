package coord

import (
	"context"
	"fmt"
	"os"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// A job whose rerun policy is before-start or never has one launch
// permission. The coordinator writes it to disk before it sends the start
// (grantLaunch), and the worker uses it up just before the project's first
// process (worker/launch.go). Everything that would run a job again asks
// mayRunAgain first: a retry, a requeue, a restart. It says yes only when
// the permission was never handed out or the worker proves it unused and
// takes it back. A machine that doesn't answer proves nothing, so its job
// ends as interrupted. A path that forgot to ask still can't run the job
// twice, since grantLaunch hands out no second permission.

// rerunDefaultKey is the fleet setting a job without a policy gets.
const rerunDefaultKey = "rerun_default"

// resolveRerun gives j its policy at submit, so a later change of the
// fleet's default doesn't reach jobs already in.
func (c *Coordinator) resolveRerun(j *model.Job) error {
	policy, err := model.ParseRerun(j.Rerun)
	if err != nil {
		return err
	}
	if policy == "" {
		if policy, err = c.store.FleetSetting(rerunDefaultKey); err != nil {
			return err
		}
	}
	j.Rerun, j.Launch = policy, nil
	return nil
}

// revokeTimeout bounds one revoke call to a connected worker.
const revokeTimeout = 10 * time.Second

// mayRunAgain says whether another attempt of j may run, given that this
// one is over or about to be stopped, and if not, why. It waits up to wait
// for a worker that is away. A permission taken back is recorded in the
// store and in j. Not under c.mu: it calls the worker.
func (c *Coordinator) mayRunAgain(j *model.Job, wait time.Duration) (bool, string) {
	if !j.RunsOnce() {
		return true, ""
	}
	if j.Rerun == model.RerunNever {
		return false, "its rerun policy is never"
	}
	if !j.LaunchUsed() {
		return true, ""
	}
	if c.refuseStart(j) {
		return true, ""
	}
	l := *j.Launch
	if l.NoProof || l.Attempt != j.Attempt() {
		return false, "it may have started"
	}
	res, err := c.revokeLaunch(l.Machine, j.ID, l.Attempt, wait)
	switch {
	case err != nil:
		return false, fmt.Sprintf("it may have started, and %s can't say (%v)", l.Machine, err)
	case res.Started:
		return false, "it had started"
	case l.Acked && !res.Known:
		return false, fmt.Sprintf("it may have started, and %s has no record of it any more", l.Machine)
	}
	if err := c.recordVoid(j, l); err != nil {
		return false, "Takt couldn't record that it hadn't started: " + err.Error()
	}
	return true, ""
}

// recordVoid notes that permission l of j was taken back unused.
func (c *Coordinator) recordVoid(j *model.Job, l model.Launch) error {
	l.Void = true
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok, err := c.store.GetJob(j.ID)
	if err == nil && ok && cur.Launch != nil && cur.Launch.Attempt == l.Attempt {
		cur.Launch = &l
		err = c.store.SaveJobDurably(cur)
	}
	if err == nil {
		j.Launch = &l
	}
	return err
}

// revokeLaunch takes the permission of a job's attempt back from machine,
// or learns that it was used.
func (c *Coordinator) revokeLaunch(machine, jobID string, attempt int, wait time.Duration) (worker.RevokeResult, error) {
	if c.revokeFn != nil {
		return c.revokeFn(machine, jobID, attempt)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	deadline := time.Now().Add(wait)
	for {
		callCtx, done := context.WithTimeout(ctx, revokeTimeout)
		res, err := remote{hub: c.hub, name: machine}.RevokeLaunch(callCtx, jobID, attempt)
		done()
		if err == nil || !link.LinkFailed(err) && ctx.Err() == nil && callCtx.Err() == nil {
			return res, err
		}
		if left := time.Until(deadline); left <= 0 || !c.waitLinked(ctx, machine, left) {
			return res, err
		}
		select { // the link is up again, or about to fail once more
		case <-ctx.Done():
			return res, err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// interrupt ends a job whose run ended (or is stopped here) without a
// verdict, and which may not run again: why says what happened, proof why
// that is final.
func (c *Coordinator) interrupt(j model.Job, m model.Machine, why, proof string, peakMemMB int) {
	if c.isStopping() {
		return // the next coordinator settles it
	}
	reason := fmt.Sprintf("%s; not run again: %s", why, proof)
	appendJobLog(j.LogPath, "interrupted: "+reason)
	fmt.Fprintf(os.Stderr, "takt: job %s interrupted: %s\n", j.ID, reason)
	c.mu.Lock()
	c.holdRoomLocked(j)
	c.mu.Unlock()
	c.finishJob(j.ID, model.StateInterrupted, model.ExitJobInterrupted, peakMemMB, 0, 0, reason, "interrupted", m)
	c.mu.Lock()
	if cancel, ok := c.cancels[j.ID]; ok {
		cancel()
		delete(c.cancels, j.ID)
	}
	c.mu.Unlock()
	go func() {
		// A machine that doesn't answer is told by its reaper pass.
		ctx, cancel := context.WithTimeout(context.Background(), RequeueStopWait)
		defer cancel()
		c.stopAttemptOn(ctx, m, j)
	}()
}

// grantLaunch records j's launch permission for machine, on disk, before
// anything is sent there. It reports false when the attempt is over, or
// when an earlier permission may have been used: then the job ends here.
// The same attempt may be granted again for its next step.
func (c *Coordinator) grantLaunch(j *model.Job, m model.Machine, machine string, noProof bool) bool {
	if !j.RunsOnce() {
		return true
	}
	attempt := j.Attempt()
	c.mu.Lock()
	cur, ok, err := c.store.GetJob(j.ID)
	if err == nil && (!ok || cur.State != model.StateRunning || cur.Attempt() != attempt) {
		c.mu.Unlock()
		return false
	}
	spent := err == nil && cur.LaunchUsed() && cur.Launch.Attempt != attempt
	if err == nil && !spent {
		if cur.LaunchUsed() {
			noProof = noProof || cur.Launch.NoProof
		}
		j.Launch = &model.Launch{Attempt: attempt, Machine: machine, At: time.Now(), NoProof: noProof}
		err = c.store.SaveJobDurably(*j)
	}
	c.mu.Unlock()
	switch {
	case spent:
		c.interrupt(*j, m, "a second start was refused", "an earlier attempt may have started", 0)
		return false
	case err != nil:
		j.Launch = nil // nothing was sent
		c.handleInfraFailure(*j, m, "record the job's start: "+err.Error(), 0)
		return false
	}
	return true
}

// launchTaken notes that the worker answered the start.
func (c *Coordinator) launchTaken(j *model.Job) {
	if j.Launch == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok, _ := c.store.GetJob(j.ID)
	if ok && cur.State == model.StateRunning && cur.Attempt() == j.Attempt() && cur.LaunchUsed() {
		l := *cur.Launch
		l.Acked = true
		cur.Launch, j.Launch = &l, &l
		_ = c.store.SaveJob(cur)
	}
}

// sharedRunUsed says whether the jobs attached to orig already had their
// run: orig's, which they shared.
func sharedRunUsed(orig model.Job) bool {
	return orig.LaunchUsed() || orig.Rerun == model.RerunNever && !orig.StartedAt.IsZero()
}

// interruptAttachedLocked ends the jobs attached to orig, whose shared run
// ended without a result and may not be repeated for them.
func (c *Coordinator) interruptAttachedLocked(orig model.Job) {
	for _, aj := range c.attachedToLocked(orig.ID) {
		aj.State = model.StateInterrupted
		aj.ExitCode = model.ExitJobInterrupted
		aj.WasteCause = "interrupted"
		aj.Reason = "job " + orig.ID + ", whose run it shared, ended (" + orig.Reason + "); not run again: that run may have started"
		aj.StartedAt = orig.StartedAt
		aj.EndedAt = orig.EndedAt
		_ = c.store.SaveJob(aj)
		go c.notifyWaiters(aj)
	}
}
