package coord

import (
	"context"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// letGo tells m's worker that j's attempt there is dealt with: its result is
// recorded and its files are here, or it goes on as another attempt. What it
// left may go from then on. The reaper repeats it for a worker that didn't
// hear it (runningAttempts).
func (c *Coordinator) letGo(j model.Job, m model.Machine) {
	if c.hub == nil || m.EphemeralJob != "" { // a job's own VM goes with it
		return
	}
	cur, ok, err := c.store.GetJob(j.ID)
	if err != nil || ok && cur.State == model.StateRunning && cur.Attempt() == j.Attempt() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = c.remoteFor(m).LetGo(ctx, j.ID, j.Attempt())
	}()
}

// runningAttempts are the attempts whose result this coordinator still waits
// for or fetches, on any machine; nil when it can't tell.
func (c *Coordinator) runningAttempts() []string {
	jobs, err := c.store.ListJobsByStates(model.StateRunning)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, worker.AttemptKey(j.ID, j.Attempt()))
	}
	return out
}
