package coord

import (
	"context"
	"errors"
	"time"

	"takt.now/takt/internal/model"
)

// A caller that stops waiting for a job which may run only once has to know
// whether it can run the command itself. Withdraw takes such a job out of
// the queue and says so only when nothing of it ran and nothing will.

// What Withdraw did.
const (
	// WithdrawnNow: it never started, and never will.
	WithdrawnNow = "withdrawn"
	// WithdrawStarted: it is on a machine, or was when it was stopped.
	WithdrawStarted = "started"
	// WithdrawEnded: it was over before.
	WithdrawEnded = "ended"
	// WithdrawUnknown: it was stopped, and its machine can't say whether
	// it had started.
	WithdrawUnknown = "unknown"
)

type WithdrawResult struct {
	Outcome string `json:"outcome"`
}

// Withdraw cancels job id with reason if it waits in the queue. One that is
// on a machine already it leaves alone, or with stop cancels too. Asked
// again, it answers the same.
func (c *Coordinator) Withdraw(id, reason string, stop bool) (WithdrawResult, error) {
	outcome := func(o string) (WithdrawResult, error) { return WithdrawResult{Outcome: o}, nil }
	for {
		c.mu.Lock()
		j, ok, err := c.store.GetJob(id)
		switch {
		case err != nil:
			c.mu.Unlock()
			return WithdrawResult{}, err
		case !ok:
			c.mu.Unlock()
			return WithdrawResult{}, errors.New("job " + id + " not found")
		case j.Withdrawn:
			c.mu.Unlock()
			return outcome(WithdrawnNow)
		case j.State.Terminal():
			c.mu.Unlock()
			return outcome(WithdrawEnded)
		}
		// Its run may be another job's, which it shares.
		run := j
		if j.AttachedTo != "" {
			if orig, ok, _ := c.store.GetJob(j.AttachedTo); ok {
				run = orig
			}
		}
		if run.State == model.StateQueued && !sharedRunUsed(run) {
			err := c.withdrawLocked(j, reason)
			c.mu.Unlock()
			if err != nil {
				return WithdrawResult{}, err
			}
			return outcome(WithdrawnNow)
		}
		c.mu.Unlock()
		if !stop {
			return outcome(WithdrawStarted)
		}
		answer := WithdrawStarted
		if j.AttachedTo == "" {
			unstarted, known := c.takenBack(&j)
			if unstarted {
				c.mu.Lock()
				cur, ok, err := c.store.GetJob(id)
				if err == nil && ok && cur.State == model.StateRunning && cur.Attempt() == j.Attempt() && !cur.LaunchUsed() {
					err = c.withdrawLocked(cur, reason)
					c.mu.Unlock()
					if err != nil {
						return WithdrawResult{}, err
					}
					return outcome(WithdrawnNow)
				}
				c.mu.Unlock()
				if err != nil {
					return WithdrawResult{}, err
				}
				continue // its start was sent meanwhile, it ended, or it is back in the queue
			}
			if !known {
				answer = WithdrawUnknown
			}
		}
		if err := c.Cancel(id, reason); err != nil {
			return WithdrawResult{}, err
		}
		return outcome(answer)
	}
}

// withdrawLocked ends j, which never started.
func (c *Coordinator) withdrawLocked(j model.Job, reason string) error {
	j.Withdrawn = true
	return c.cancelJobLocked(j, reason, "cancelled")
}

// takenBack makes sure that nothing of running job j starts any more.
// unstarted says that nothing had, known that its machine could tell.
func (c *Coordinator) takenBack(j *model.Job) (unstarted, known bool) {
	if c.refuseStart(j) {
		return true, true
	}
	if !j.RunsOnce() {
		return false, true // nobody asked for proof
	}
	if !j.LaunchUsed() {
		// Its start isn't sent, and none is once it is cancelled.
		return true, true
	}
	l := *j.Launch
	if l.NoProof || l.Attempt != j.Attempt() {
		return false, false
	}
	res, err := c.revokeLaunch(l.Machine, j.ID, l.Attempt, 0)
	switch {
	case err != nil || l.Acked && !res.Known && !res.Started:
		return false, false
	case res.Started:
		return false, true
	}
	return c.recordVoid(j, l) == nil, false
}

// Withdraw is Coordinator.Withdraw. It keeps asking a coordinator that
// doesn't answer, such as one that restarts, until ctx is over.
func (c *Client) Withdraw(ctx context.Context, jobID string, stop bool) (string, error) {
	path := "/jobs/" + jobID + "/withdraw"
	if stop {
		path += "?stop=1"
	}
	for {
		var res WithdrawResult
		err := c.doJSON(ctx, "POST", path, nil, &res)
		if err == nil || ctx.Err() != nil || !isTransientCoordError(err) {
			return res.Outcome, err
		}
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(200 * time.Millisecond):
		}
	}
}
