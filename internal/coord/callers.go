package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"takt.now/takt/internal/model"
)

// The coordinator sees a takt run on its own machine end, and ends its job.
// One on another computer can be killed, sleep or lose its network without
// a word, so its job lives on a lease, which someone waiting for the job
// keeps up. A detached job needs nobody.
//
// What tells a killed caller from a computer that sleeps is that computer's
// own worker. While its link is up, the computer is there and the caller is
// not. While it is down, the caller most likely waits as well as it can, and
// its job goes on, queued ones too, for the fleet's caller-lease. A computer
// with no worker running counts as down: nobody can say its caller is gone.

// CallerLease is how long a job goes on with nobody waiting for it while its
// caller's computer is there. It is longer than a vanished computer still
// looks linked (link.PingEvery and PingTimeout).
var CallerLease = 60 * time.Second

const (
	callerLeaseKey = "caller_lease"
	// DefaultAwayLease is the same while that computer is away.
	DefaultAwayLease = 30 * time.Minute

	// callerRound is how often a waiting takt run on another computer asks
	// again. A connection that is only open proves nothing: a computer that
	// lost its power never closes its own.
	callerRound = 5 * time.Second
	// callerAnswer bounds one such question, so that a connection the
	// network forgot is replaced well within the lease.
	callerAnswer = callerRound + 15*time.Second

	// ReasonCallerGone is why a job ended whose takt run on another computer
	// is gone while that computer is there.
	ReasonCallerGone = "nobody has waited for it for a minute, and its computer is there: its takt run ended"
	// ReasonCallerAway is why one ended whose caller's computer stayed away.
	ReasonCallerAway = "its takt run's computer was asleep or off the network for longer than the fleet's caller-lease"
)

// CallerGone says whether a job ended because nobody waited for it anymore.
func CallerGone(reason string) bool {
	return reason == ReasonCallerGone || reason == ReasonCallerAway
}

// ParseCallerLease reads the setting caller-lease.
func ParseCallerLease(s string) (time.Duration, error) {
	if s == "" {
		return DefaultAwayLease, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < CallerLease {
		return 0, fmt.Errorf("caller lease %q: give a time of %s or more, like 10m or 2h", s, CallerLease)
	}
	return d, nil
}

func (c *Coordinator) awayLease() time.Duration {
	s, _ := c.store.FleetSetting(callerLeaseKey)
	d, err := ParseCallerLease(s)
	if err != nil {
		return DefaultAwayLease
	}
	return d
}

// aloneJob is a job nobody waits for.
type aloneJob struct {
	since time.Time // when this coordinator first saw it so
	there time.Time // since when its caller's computer is there, zero while it is away
}

// silentCallersLocked are those of jobs that nobody has waited for during a
// whole lease, with why they end. The time counts from when this coordinator
// first saw a job alone, so a restart gives every caller the whole lease
// again, and so does a computer that comes back, with the short one.
func (c *Coordinator) silentCallersLocked(jobs ...[]model.Job) map[string]string {
	now, away := time.Now(), c.awayLease()
	alone, silent := map[string]aloneJob{}, map[string]string{}
	for _, js := range jobs {
		for _, j := range js {
			if j.Detached || j.SubmitterPID > 0 || len(c.waiters[j.ID]) > 0 {
				continue
			}
			a, seen := c.alone[j.ID]
			if !seen {
				a.since = now
			}
			if there, linked := c.callerThereLocked(j); !there {
				a.there = time.Time{}
			} else if a.there.IsZero() {
				a.there = now
			} else if linked.After(a.there) {
				a.there = linked
			}
			alone[j.ID] = a
			switch {
			case !a.there.IsZero() && now.Sub(a.there) >= CallerLease:
				silent[j.ID] = ReasonCallerGone
			case a.there.IsZero() && now.Sub(a.since) >= away:
				silent[j.ID] = ReasonCallerAway
			}
		}
	}
	c.alone = alone
	return silent
}

// callerThereLocked says whether the computer j's caller runs on is there,
// and when it last linked, if its worker has since this coordinator started.
// One that was gone for a moment can be back before anyone saw it gone, and
// its caller needs its time to ask again.
func (c *Coordinator) callerThereLocked(j model.Job) (there bool, linked time.Time) {
	if j.Submitter == "" {
		return true, time.Time{} // this one
	}
	return c.hub != nil && c.hub.Connected(j.Submitter), c.connectedAt[j.Submitter]
}

// endSilentLocked ends job j, whose caller is gone, for reason why, and
// reports whether it did. One that may run any number of times and is on a machine finishes,
// and so does one whose run others share.
func (c *Coordinator) endSilentLocked(j model.Job, why string) bool {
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
		return c.withdrawLocked(j, why) == nil
	}
	return c.cancelJobLocked(j, why, "cancelled") == nil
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
		if cur, ok, serr := c.jobForCaller(jobID); serr == nil && ok {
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
	askCtx, cancel := withWallTimeout(ctx, callerAnswer)
	defer cancel()
	err = c.doJSON(askCtx, "GET", path+"?round="+callerRound.String(), nil, &j)
	if err != nil {
		return j, askCtx.Err() != nil || isTransientCoordError(err) || lostConnection(err), err
	}
	return j, !j.State.Terminal(), nil
}

// wallTick is how soon a timeout by the clock on the wall is noticed.
var wallTick = time.Second

// withWallTimeout is context.WithTimeout that counts the time this computer
// sleeps too. Go's timers stand still then on most systems, and a question
// asked before the sleep would wait out the rest of its time on a dead
// connection after it.
func withWallTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, d)
	end := time.Now().Add(d).Round(0) // Round drops the reading that stands still
	go func() {
		t := time.NewTicker(wallTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if time.Now().Round(0).After(end) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

// awakeTick is how the time this computer is awake is counted: a tick that
// comes late, as after a sleep, counts for two at most.
var awakeTick = 500 * time.Millisecond

func awakeSince(last, now time.Time) time.Duration { return min(now.Sub(last), 2*awakeTick) }

// withAwakeTimeout is context.WithTimeout that leaves out the time this
// computer sleeps or stops this process, on every system.
func withAwakeTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		t := time.NewTicker(awakeTick)
		defer t.Stop()
		for last := time.Now(); d > 0; {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				d -= awakeSince(last, now)
				last = now
			}
		}
	}()
	return ctx, cancel
}

// AskAgain calls ask until the coordinator answers it, for as long as limit
// from the first failure: a computer that just woke up can lose its network
// once more. waiting is called once, with that failure.
func AskAgain(ctx context.Context, limit time.Duration, ask func() error, waiting func(error)) error {
	backoff := 200 * time.Millisecond
	var late context.Context // from the first failure: ask itself may have slept
	for {
		err := ask()
		if err == nil || !lostConnection(err) || ctx.Err() != nil {
			return goneOr(ctx, err)
		}
		if late == nil {
			var cancel context.CancelFunc
			late, cancel = withAwakeTimeout(ctx, limit)
			defer cancel()
			waiting(err)
		} else if late.Err() != nil {
			return goneOr(ctx, err)
		}
		select {
		case <-ctx.Done():
			return goneOr(ctx, err)
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 2*time.Second)
	}
}

// lostConnection says whether err is a request whose answer didn't come, or
// not all of it, as opposed to an answer that refuses.
func lostConnection(err error) bool {
	var op *net.OpError
	return Unreachable(err) || errors.As(err, &op) || errors.Is(err, io.ErrUnexpectedEOF) ||
		strings.Contains(err.Error(), "client connection lost")
}
