package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// saidAway is set once askAgain said that answers don't come.
var saidAway atomic.Bool

// attend is client.Attend for a command that waits for job id ("" for one
// that is being submitted), and says once when the coordinator is away.
func attend(ctx context.Context, client *coord.Client, id string) (context.Context, func()) {
	limit, err := coord.GoneAfter()
	if err != nil {
		fatal(err)
	}
	if id != "" {
		id = " for " + id
	}
	return client.Attend(ctx, func() {
		if saidAway.Load() {
			return
		}
		fmt.Fprintf(os.Stderr, "takt: the coordinator doesn't answer; still waiting%s, for %s at most\n", id, short(limit))
	})
}

// waitGoneError is a wait for job id that ended because the coordinator
// stayed away: nobody here can say what became of the job.
type waitGoneError struct {
	id  string
	err *coord.GoneError
}

func (e waitGoneError) Unwrap() error { return e.err }
func (e waitGoneError) Error() string {
	return fmt.Sprintf("the coordinator hasn't answered for %s, so this stopped waiting (exit %d). %s may have run, or may still run: once the coordinator is back, takt wait %s has its result. See it before you run the command again.",
		short(e.err.For), model.ExitJobInterrupted, e.id, e.id)
}

// waitGone names job id in err when the coordinator stayed away.
func waitGone(id string, err error) error {
	var gone *coord.GoneError
	if errors.As(err, &gone) {
		return waitGoneError{id: id, err: gone}
	}
	return err
}

// short is d without its zero minutes and seconds.
func short(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
