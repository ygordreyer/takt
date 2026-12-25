package coord

import (
	"os"
	"path/filepath"

	"takt.now/takt/internal/model"
)

// relocateLogs points the jobs' logs at this state directory's logs when
// they name another: a state directory that moved (a per-user install
// moved into the system install by takt setup) keeps its database's old
// paths, and a job attached again or read back would find no log there.
func (c *Coordinator) relocateLogs() {
	jobs, err := c.store.ListJobsByStates(model.StateQueued, model.StateRunning, model.StateDone, model.StateFailed, model.StateCancelled, model.StateLost, model.StateInterrupted)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.LogPath == "" || filepath.Dir(j.LogPath) == c.logsDir {
			continue
		}
		moved := filepath.Join(c.logsDir, filepath.Base(j.LogPath))
		if _, err := os.Stat(j.LogPath); err == nil {
			continue // where it says (a log kept elsewhere on purpose)
		}
		if _, err := os.Stat(moved); err != nil {
			continue
		}
		j.LogPath = moved
		_ = c.store.SaveJob(j)
	}
}
