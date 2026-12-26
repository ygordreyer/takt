package coord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// A command that waits for a job rides out a coordinator that restarts,
// updates or is cut off for a while. One that never comes back would keep it
// for good, so it ends after a time without a single answer.

const (
	// GoneAfterEnv is how long a command goes on without an answer.
	GoneAfterEnv = "TAKT_COORDINATOR_GONE_AFTER"
	// DefaultGoneAfter is as long as a job outlives a caller that is away.
	DefaultGoneAfter = DefaultAwayLease
)

var (
	// quietFor is how long a coordinator may say nothing before it is asked
	// whether it is there, and how long it may be away before a word on it.
	quietFor = 10 * time.Second
	// goneAskEvery is how often it is asked while it is away.
	goneAskEvery = time.Second
	// goneAnswer bounds one such question.
	goneAnswer = callerAnswer
)

// GoneError ends a wait for a coordinator that stayed away. It says nothing
// about the job.
type GoneError struct{ For time.Duration }

func (e *GoneError) Error() string {
	return fmt.Sprintf("the coordinator hasn't answered for %s", e.For)
}

// GoneAfter reads GoneAfterEnv.
func GoneAfter() (time.Duration, error) {
	s := os.Getenv(GoneAfterEnv)
	if s == "" {
		return DefaultGoneAfter, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < quietFor {
		return DefaultGoneAfter, fmt.Errorf("%s=%q: give a time of %s or more, like 30m or 2h", GoneAfterEnv, s, quietFor)
	}
	return d, nil
}

type attended struct{}

// Attend returns a context that ends, with a GoneError as its cause, once
// the coordinator hasn't answered for GoneAfter. Any answer starts that time
// over, and time in which this computer sleeps is none of it. quiet, if not
// nil, is called once, when a silence begins to matter. done ends the watch.
// Inside another Attend it changes nothing.
func (c *Client) Attend(ctx context.Context, quiet func()) (watched context.Context, done func()) {
	if ctx.Value(attended{}) != nil {
		return ctx, func() {}
	}
	limit, _ := GoneAfter()
	ctx, cancel := context.WithCancelCause(context.WithValue(ctx, attended{}, true))
	over := make(chan struct{})
	go func() {
		defer close(over)
		c.watchSilence(ctx, limit, quiet, func() { cancel(&GoneError{For: limit}) })
	}()
	return ctx, func() {
		cancel(nil)
		<-over
	}
}

func (c *Client) watchSilence(ctx context.Context, limit time.Duration, quiet, gone func()) {
	tick := time.NewTicker(awakeTick)
	defer tick.Stop()
	last, answers, misses := time.Now(), c.answers.Load(), c.misses.Load()
	var idle time.Duration // since the last answer or question
	var lost bool          // something went without an answer since the last one
	var away time.Duration // since then
	var asking chan struct{}
	for {
		unanswered := false
		select {
		case <-ctx.Done():
			return
		case <-asking:
			asking, unanswered = nil, true
		case now := <-tick.C:
			idle += awakeSince(last, now)
			if lost {
				away += awakeSince(last, now)
			}
			last = now
		}
		if n := c.answers.Load(); n != answers {
			answers, misses = n, c.misses.Load()
			idle, lost, away = 0, false, 0
			continue
		}
		lost = lost || c.misses.Load() != misses
		if away >= quietFor && quiet != nil {
			quiet()
			quiet = nil
		}
		if unanswered && away >= limit {
			gone()
			return
		}
		if asking == nil && (idle >= quietFor || lost && idle >= goneAskEvery) {
			idle = 0
			end := make(chan struct{})
			asking = end
			go func() {
				defer close(end)
				askCtx, cancel := withWallTimeout(ctx, goneAnswer)
				defer cancel()
				_ = c.doJSON(askCtx, "GET", "/alive", nil, nil) // any answer will do
			}()
		}
	}
}

// goneOr is err, or the GoneError that ended ctx.
func goneOr(ctx context.Context, err error) error {
	var gone *GoneError
	if err != nil && errors.As(context.Cause(ctx), &gone) {
		return gone
	}
	return err
}
