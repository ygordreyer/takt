package coord

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"takt.now/takt/internal/model"
)

func (c *Coordinator) outputFailure(j model.Job, m model.Machine, err error) {
	c.mu.Lock()
	still := c.isRunLocked(j.ID, j.Attempt())
	c.writeHold = time.Now().Add(time.Minute)
	c.mu.Unlock()
	if still {
		c.interrupt(j, m, "the coordinator couldn't save the job's output: "+err.Error(), "the command may already have started", 0)
	}
}

// A full database can still answer "running" long after the worker stopped.
// Wait and logs --follow must see the same end, even for a caller that
// connects after the last notification.
func (c *Coordinator) jobForCaller(id string) (model.Job, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.callerJobLocked(id)
}

func (c *Coordinator) callerJobLocked(id string) (model.Job, bool, error) {
	if j, ok := c.unsaved[id]; ok {
		return j, true, nil
	}
	return c.store.GetJob(id)
}

func (c *Coordinator) unsavedPath(id string) string {
	return filepath.Join(c.logsDir, filepath.Base(id)+".interrupted")
}

func (c *Coordinator) saveEndLocked(j model.Job) model.Job {
	if err := c.store.SaveJob(j); err != nil {
		fmt.Fprintf(os.Stderr, "takt: saving the end of job %s: %v\n", j.ID, err)
		// A result that cannot be recorded is uncertain, even if the
		// worker succeeded. Never authorize another run on that basis.
		j = c.unsavedEnd(j)
		// Only the name has to survive a restart. If even a new directory
		// entry fails, the run already has an offset file on this disk.
		if err := os.WriteFile(c.unsavedPath(j.ID), nil, 0600); err != nil && j.AttachedTo == "" {
			_ = os.Rename(attachOffsetPath(j.LogPath), c.unsavedPath(j.ID))
		}
	}
	return j
}

func (c *Coordinator) unsavedEnd(j model.Job) model.Job {
	j.State, j.ExitCode = model.StateInterrupted, model.ExitJobInterrupted
	j.Reason = "the coordinator couldn't save the job's result. The command may have run"
	j.WasteCause, j.EndedAt, j.Starting = "interrupted", time.Now(), false
	if c.unsaved == nil {
		c.unsaved = make(map[string]model.Job)
	}
	c.unsaved[j.ID] = j
	c.writeHold = time.Now().Add(time.Minute)
	return j
}

func (c *Coordinator) recoverUnsaved() {
	active, _ := c.store.ListJobsByStates(model.StateRunning, model.StateQueued)
	for _, j := range active {
		if _, err := os.Stat(c.unsavedPath(j.ID)); err == nil {
			c.unsavedEnd(j)
		}
	}
	c.retryEndsLocked()
}

func (c *Coordinator) retryEndsLocked() {
	for id, j := range c.unsaved {
		if c.store.SaveJob(j) == nil {
			delete(c.unsaved, id)
			_ = os.Remove(c.unsavedPath(id))
		}
	}
}
