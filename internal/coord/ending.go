package coord

import (
	"context"
	"fmt"
	"os"
	"time"

	"takt.now/takt/internal/model"
)

// A job that is stopped is over for whoever waits for it at once, but its
// processes take a moment to end on its machine. Until the worker says they
// have, the job's memory and cores stay taken there, so nothing starts in
// room that isn't free yet. (Its seats have a proof of their own, seats.go.)

// stopWait bounds a stop: TERM, StopGrace, KILL, and what a job left
// behind after it.
var stopWait = 2 * time.Minute

// holdRoomLocked keeps the room of j's run on its machine until freeRoom.
// c.mu is held.
func (c *Coordinator) holdRoomLocked(j model.Job) {
	if j.Machine == "" || j.State == model.StateQueued {
		return
	}
	j.State = model.StateRunning // to the scheduler, whatever its waiters were told
	if c.ending == nil {
		c.ending = map[string]model.Job{}
	}
	c.ending[runKey(j)] = j
}

// freeRoom gives back what the runs of jobID on machine held.
func (c *Coordinator) freeRoom(jobID, machine string) {
	c.mu.Lock()
	for key, j := range c.ending {
		if j.ID == jobID && j.Machine == machine {
			delete(c.ending, key)
		}
	}
	c.mu.Unlock()
	c.triggerTick()
}

// withEndingLocked is running plus the runs that are still ending: what
// takes room on the machines. c.mu is held.
func (c *Coordinator) withEndingLocked(running []model.Job) []model.Job {
	if len(c.ending) == 0 {
		return running
	}
	out := append(make([]model.Job, 0, len(running)+len(c.ending)), running...)
	listed := make(map[string]bool, len(running))
	for _, j := range running {
		listed[runKey(j)] = true
	}
	for key, j := range c.ending {
		if !listed[key] {
			out = append(out, j)
		}
	}
	return out
}

// stopAndFree stops a job on m and gives its room back once the worker
// says nothing of it is left. What it had left behind goes in its log. A
// worker that can't be reached holds no room: the reaper stops the job
// once it answers.
func (c *Coordinator) stopAndFree(ctx context.Context, m model.Machine, jobID string) error {
	defer c.freeRoom(jobID, m.Name)
	res, err := c.remoteFor(m).StopJob(ctx, jobID)
	if res.Left != "" {
		if j, ok, _ := c.store.GetJob(jobID); ok {
			appendJobLog(j.LogPath, res.Left)
		}
	}
	return err
}

// stopOnWorker stops a job on m. It waits a few seconds, for a job that
// stops at once to be over when this returns; a slower one goes on ending
// with its room held.
func (c *Coordinator) stopOnWorker(m model.Machine, jobID string) {
	c.mu.Lock()
	if j, ok, _ := c.store.GetJob(jobID); ok && j.Machine == m.Name {
		c.holdRoomLocked(j)
	}
	c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), stopWait)
		defer cancel()
		if err := c.stopAndFree(ctx, m, jobID); err != nil {
			fmt.Fprintf(os.Stderr, "takt: stopping job %s on %s: %v\n", jobID, m.Name, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}
