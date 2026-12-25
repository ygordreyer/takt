package coord

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// A placed job counts as starting until its command runs. Its worker asks
// right before that (worker/permission.go), and here is where it is decided,
// once per attempt and on disk first: grantStart lets the attempt start, or
// refuseStart takes it back, and whichever comes second does nothing. So a
// job stuck on a machine that gives it no processor time moves on without
// that machine's word, and can't start there when the machine wakes up.

const startLimitKey = "start_limit"

// DefaultStartLimit is how long a job's command may take to start once its
// files are in place, before the job goes to another machine.
const DefaultStartLimit = 30 * time.Second

// ParseStartLimit reads the setting: a duration, or off (0).
func ParseStartLimit(s string) (time.Duration, error) {
	if s == "" {
		return DefaultStartLimit, nil
	}
	if s == "off" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Second {
		return 0, fmt.Errorf("start limit %q: give a time of a second or more, like 30s or 2m, or off", s)
	}
	return d, nil
}

func (c *Coordinator) startLimit() time.Duration {
	s, _ := c.store.FleetSetting(startLimitKey)
	d, err := ParseStartLimit(s)
	if err != nil {
		return DefaultStartLimit
	}
	return d
}

var (
	startWatchTick = 500 * time.Millisecond
	// startCallTimeout bounds a start-state call, which the worker itself
	// answers within 20 seconds.
	startCallTimeout = 30 * time.Second
	// takeBackAgain is how long until a job that couldn't leave tries again.
	takeBackAgain = 5 * time.Second
	// takeBackStopWait is how long a job that left waits for its old
	// machine to stop what is left of it, which can't start anyway.
	takeBackStopWait = 5 * time.Second
)

// sendStart starts j's attempt on machine, m or the VM on it.
func (c *Coordinator) sendStart(ctx context.Context, j *model.Job, m model.Machine, machine string, req worker.ExecRequest) error {
	if cur, ok, _ := c.store.GetMachine(machine); ok {
		m = cur
	}
	if j.Here || !m.AsksToStart { // a --here job has nowhere else to go
		if err := c.remoteForJob(m, *j).StartDetachedJob(ctx, req); err != nil {
			return err
		}
		c.markStarted(j.ID, j.Attempt())
		return nil
	}
	c.mu.Lock()
	cur, ok, err := c.store.GetJob(j.ID)
	if err == nil && ok && cur.State == model.StateRunning && cur.Attempt() == j.Attempt() {
		cur.Permit = &model.Permit{Attempt: j.Attempt()}
		j.Permit, j.Starting = cur.Permit, cur.Starting
		err = c.store.SaveJob(cur)
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return c.remoteForJob(m, *j).StartAsking(ctx, req)
}

// grantStart lets an attempt's command start, unless the attempt was taken
// back or is over.
func (c *Coordinator) grantStart(jobID string, attempt int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok, err := c.store.GetJob(jobID)
	if err != nil || !ok || cur.State != model.StateRunning || cur.Attempt() != attempt ||
		cur.Permit == nil || cur.Permit.Attempt != attempt || cur.Permit.Refused {
		return false
	}
	if cur.Permit.Given {
		return true // said before; the worker may not have heard
	}
	cur.Permit = &model.Permit{Attempt: attempt, Given: true}
	return c.store.SaveJobDurably(cur) == nil
}

// refuseStart takes j's attempt back when its command was never let start.
func (c *Coordinator) refuseStart(j *model.Job) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refuseStartLocked(j)
}

func (c *Coordinator) refuseStartLocked(j *model.Job) bool {
	cur, ok, err := c.store.GetJob(j.ID)
	if err != nil || !ok || cur.Attempt() != j.Attempt() || !cur.Unpermitted() || cur.Launch != nil && cur.Launch.NoProof {
		return false
	}
	cur.Permit = &model.Permit{Attempt: cur.Attempt(), Refused: true}
	if cur.LaunchUsed() && cur.Launch.Attempt == cur.Attempt() {
		l := *cur.Launch
		l.Void = true
		cur.Launch = &l
	}
	if c.store.SaveJobDurably(cur) != nil {
		return false
	}
	j.Permit, j.Launch = cur.Permit, cur.Launch
	return true
}

// markStarted notes that an attempt's command runs.
func (c *Coordinator) markStarted(jobID string, attempt int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok, _ := c.store.GetJob(jobID); ok && cur.Starting && cur.State == model.StateRunning && cur.Attempt() == attempt {
		cur.Starting = false
		_ = c.store.SaveJob(cur)
	}
}

// watchStart answers an attempt's question and sees it start, or takes it
// back when it doesn't. ctx ends with the attempt.
func (c *Coordinator) watchStart(ctx context.Context, j model.Job, m model.Machine) {
	attempt := j.Attempt()
	phases := make(chan string)
	go func() {
		seen := worker.StartSent
		for ctx.Err() == nil {
			callCtx, cancel := context.WithTimeout(ctx, startCallTimeout)
			p, err := c.remoteFor(m).StartPhase(callCtx, j.ID, attempt, seen)
			cancel()
			if err != nil {
				if link.LinkFailed(err) {
					c.waitLinked(ctx, m.Name, startCallTimeout)
				}
				select {
				case <-ctx.Done():
				case <-time.After(startWatchTick):
				}
				continue
			}
			if p == seen {
				continue
			}
			seen = p
			select {
			case phases <- p:
			case <-ctx.Done():
			}
		}
	}()

	limit := c.startLimit()
	if j.Permit.Refused { // by a coordinator that stopped right after
		if left, _ := c.takeBack(j, m, limit); left {
			return
		}
	}
	phase, stuckSince := worker.StartSent, time.Now()
	granted, told := false, false
	grant := func() {
		if granted = c.grantStart(j.ID, attempt); granted {
			stuckSince = time.Now()
			go c.sendPermit(ctx, j.ID, attempt, m)
		}
	}
	tick := time.NewTicker(startWatchTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-phases:
			if phase == worker.StartReady && p == worker.StartAsking {
				// still the same wait
			} else {
				stuckSince = time.Now()
			}
			phase = p
			switch p {
			case worker.StartAsking:
				grant()
			case worker.StartStarted:
				c.markStarted(j.ID, attempt)
				return
			case worker.StartVoid, worker.StartEnded:
				return
			}
		case <-tick.C:
			if phase == worker.StartAsking && !granted {
				grant() // it couldn't be recorded
			}
			limit = c.startLimit()
			// Getting its files has no limit: a big repository takes long.
			if limit <= 0 || phase == worker.StartTaken || time.Since(stuckSince) < limit {
				continue
			}
			left, why := c.takeBack(j, m, limit)
			if left {
				return
			}
			if why != "" && !told {
				told = true
				appendJobLog(j.LogPath, why)
			}
			stuckSince = time.Now().Add(takeBackAgain - limit)
		}
	}
}

// sendPermit tells the worker, until it heard.
func (c *Coordinator) sendPermit(ctx context.Context, jobID string, attempt int, m model.Machine) {
	for ctx.Err() == nil {
		callCtx, cancel := context.WithTimeout(ctx, revokeTimeout)
		err := c.remoteFor(m).Permit(callCtx, jobID, attempt)
		cancel()
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(startWatchTick):
		}
	}
}

// takeBack moves a job whose command didn't start within limit to another
// machine. It reports false when the job stays, and why if that is worth
// telling.
func (c *Coordinator) takeBack(j model.Job, m model.Machine, limit time.Duration) (bool, string) {
	host := c.hostOf(m)
	cur, ok, _ := c.store.GetJob(j.ID)
	if !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		return true, ""
	}
	stuck := fmt.Sprintf("its command didn't start on %s within %s of its files being there", host.Name, limit)
	if cur.Rerun == model.RerunNever {
		return false, stuck + "; its rerun policy keeps it there"
	}
	now := time.Now()
	cur.TriedMachines, cur.TriedAt = append(cur.TriedMachines, host.Name), now
	refused := cur.Permit != nil && cur.Permit.Refused // it can only leave
	if !refused && !c.fitsSomewhere(cur, now) {
		return false, stuck + "; no other machine can take it now, so it waits there"
	}
	if !c.refuseStart(&cur) {
		// Its permission was given, so only the worker knows whether it was
		// used, and takes it back if not.
		res, err := c.revokeLaunch(m.Name, j.ID, j.Attempt(), 0)
		switch {
		case err != nil || !res.Known:
			return false, stuck + ", and it can't be told whether it still will"
		case res.Started:
			c.markStarted(j.ID, j.Attempt())
			return true, ""
		}
	}
	c.mu.Lock()
	latest, ok, _ := c.store.GetJob(j.ID)
	if !ok || latest.State != model.StateRunning || latest.Attempt() != j.Attempt() {
		c.mu.Unlock()
		return true, ""
	}
	latest.TriedMachines, latest.TriedAt = cur.TriedMachines, now
	if latest.LaunchUsed() {
		l := *latest.Launch
		l.Void = true
		latest.Launch = &l
	}
	err := c.store.SaveJobDurably(latest)
	c.mu.Unlock()
	if err != nil {
		return false, ""
	}
	fmt.Fprintf(os.Stderr, "takt: job %s: %s; it goes to another machine\n", j.ID, stuck)
	return c.requeue(j.ID, host, stuck+"; back to the queue to run elsewhere", takeBackStopWait), ""
}

// fitsSomewhere says whether some machine online now could take j, which
// keeps off those it tried.
func (c *Coordinator) fitsSomewhere(j model.Job, now time.Time) bool {
	machines, err := c.store.ListMachines()
	if err != nil {
		return false
	}
	if grants, err := c.store.SeatGrants(); err != nil || slices.ContainsFunc(grants, func(g model.SeatGrant) bool {
		return g.JobID == j.ID && g.Attempt == j.Attempt() && len(g.Under) > 0
	}) {
		return false // it runs where the job around it holds the seat
	}
	history, _ := c.store.LoadHistoryStats()
	running, _ := c.store.ListJobsByStates(model.StateRunning)
	// As it would wait in the queue: what it was given here says nothing
	// about the size it can start with elsewhere.
	backToQueue(&j)
	probe := []model.Job{j}
	c.mu.Lock()
	c.sealedForLocked(probe) // only where a box of its secrets is
	promise(c.memoryPolicy(), probe, history)
	c.mu.Unlock()
	used := sched.UsageOf(machines, running, history, now)
	n, _ := sched.ClampNeeds(machines, used, probe[0], sched.EffectiveNeeds(probe[0], history), now)
	for _, m := range machines {
		if sched.MachineFitsStatic(m, probe[0], n, now) {
			return true
		}
	}
	return false
}
