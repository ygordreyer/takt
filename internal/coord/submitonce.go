package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"takt.now/takt/internal/model"
)

// A submit whose answer got lost may have been taken. The client names the
// job itself and sends the same one again, and the coordinator answers a
// name it has with that job, so one takt run is one job.

// SubmitRetryFor is how long a client keeps asking about a submit that was
// sent and not answered.
var SubmitRetryFor = 20 * time.Second

// SubmitUnansweredError is a submit that reached the coordinator, or may
// have, with no answer since: the job may run. It is never "unreachable",
// which would run the command here as well.
type SubmitUnansweredError struct {
	JobID string
	Err   error
}

func (e *SubmitUnansweredError) Error() string {
	return fmt.Sprintf("the coordinator stopped answering as it took job %s, which may be queued or running (%v). See it with takt wait %s before running the command again", e.JobID, e.Err, e.JobID)
}

func submitOnce(ctx context.Context, id string, send func(context.Context) error) error {
	var sent atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})
	var deadline time.Time // from the first lost answer, which a sleep can delay past any
	for {
		err := send(traced)
		if !sent.Load() || !answerLost(err) {
			return err
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(SubmitRetryFor)
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return &SubmitUnansweredError{JobID: id, Err: err}
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// answerLost says whether err leaves open what the coordinator did: the
// connection failed, or its answer was cut short.
func answerLost(err error) bool {
	var unreachable *UnreachableError
	return errors.As(err, &unreachable) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// alreadySubmitted is the job a client sends again, by its name.
func (c *Coordinator) alreadySubmitted(j model.Job) (model.Job, bool, error) {
	if j.ID == "" {
		return j, false, nil
	}
	cur, ok, err := c.store.GetJob(j.ID)
	if err != nil || !ok {
		return j, false, err
	}
	if cur.Submitter != j.Submitter || cur.Command != j.Command {
		return j, false, fmt.Errorf("there is another job %s already", j.ID)
	}
	return cur, true, nil
}
