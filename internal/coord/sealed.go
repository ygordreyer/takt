package coord

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// Queued jobs' secrets outlive a coordinator restart as the sealed boxes the
// submitter made, one per machine, each openable only with that machine's
// worker key. They are never decrypted here: the coordinator can't. Each job's
// boxes are one 0600 file in a 0700 folder beside the database (never in it,
// never in a log), removed when the job ends.

func (c *Coordinator) sealedDir() string { return filepath.Join(c.stateDir, "sealed") }

func (c *Coordinator) sealedPath(jobID string) string {
	return filepath.Join(c.sealedDir(), filepath.Base(jobID)+".json")
}

// keepSealedLocked records a job's sealed secrets in memory and on disk.
func (c *Coordinator) keepSealedLocked(jobID string, sealed map[string]string) error {
	c.sealedSecrets[jobID] = sealed
	return c.writeSealedLocked(jobID, sealed)
}

// renameSealedLocked moves the boxes sealed for machine from to machine to,
// in memory and on disk, for every job still waiting on them. Boxes are
// keyed by machine name, so a machine that changes its name (the
// coordinator's own "local" becoming its worker's name) would otherwise
// leave its queued and retried jobs with no box for it, and they would
// fail with their secrets "missing". A box already kept under to stays.
func (c *Coordinator) renameSealedLocked(from, to string) {
	if from == to {
		return
	}
	for id, sm := range c.sealedSecrets {
		box, ok := sm[from]
		if !ok {
			continue
		}
		moved := make(map[string]string, len(sm))
		for k, v := range sm {
			if k != from {
				moved[k] = v
			}
		}
		if _, have := moved[to]; !have {
			moved[to] = box
		}
		c.sealedSecrets[id] = moved
		if err := c.writeSealedLocked(id, moved); err != nil {
			// Kept in memory; only a restart before the job runs would lose it.
			fmt.Fprintf(os.Stderr, "takt: could not keep job %s's sealed secrets for %s across a restart: %v\n", id, to, err)
		}
	}
}

// sealedForLocked sets, on each job with secrets, the machines holding a
// box of them (sched places it only there). A job whose boxes are gone
// gets an empty list: no machine can run it.
func (c *Coordinator) sealedForLocked(jobs []model.Job) {
	for i := range jobs {
		if len(jobs[i].SecretNames) == 0 || jobs[i].Here {
			continue
		}
		jobs[i].SealedFor = slices.Sorted(maps.Keys(c.sealedSecrets[jobs[i].ID]))
		if jobs[i].SealedFor == nil {
			jobs[i].SealedFor = []string{}
		}
	}
}

// unsealedWhy says why no machine holding j's sealed secrets can ever run
// it, or "" when one can. j.SealedFor is set (sealedForLocked).
func unsealedWhy(machines []model.Machine, j model.Job, kept bool) string {
	if j.SealedFor == nil {
		return ""
	}
	if !kept {
		return fmt.Sprintf("secret %s missing after coordinator restart; resubmit", strings.Join(j.SecretNames, ", "))
	}
	var holders, others []model.Machine
	for _, m := range machines {
		switch {
		case m.EphemeralJob != "":
		case slices.Contains(j.SealedFor, m.Name):
			holders = append(holders, m)
		default:
			others = append(others, m)
		}
	}
	if len(holders)+len(others) == 0 {
		return "" // no machine known yet: nothing to judge by
	}
	if len(holders) > 0 && RefuseImpossible(holders, j) == "" {
		return "" // one of them can run it, now or once it has room
	}
	// Name the machines it could run on but has no box for.
	var could []string
	for _, m := range others {
		if RefuseImpossible([]model.Machine{m}, j) == "" {
			could = append(could, m.Name)
		}
	}
	if len(could) == 0 {
		if len(holders) == 0 {
			return fmt.Sprintf("secret %s was sealed for no machine in the fleet; resubmit", strings.Join(j.SecretNames, ", "))
		}
		return RefuseImpossible(holders, j)
	}
	return sched.UnsealedFor(joinAnd(could))
}

// failUnplaceableLocked ends queued job j, which no machine can ever run
// (none holds its secrets, or has its program), saying why in its log and
// its reason.
func (c *Coordinator) failUnplaceableLocked(j model.Job, why string, exit int) {
	j.SealedFor = nil
	j.State = model.StateFailed
	j.ExitCode = exit
	j.Reason = why
	j.EndedAt = time.Now()
	if j.LogPath != "" {
		if f, err := os.OpenFile(j.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = fmt.Fprintln(joblog.Notes(f), "takt:", why)
			_ = f.Close()
		}
	}
	_ = c.store.SaveJob(j)
	c.releaseAttachedLocked(j)
	fmt.Fprintf(os.Stderr, "takt: job %s failed: %s\n", j.ID, why)
	c.notifyWaitersLocked(j)
}

// joinAnd words names as "a", "a and b", "a, b and c".
func joinAnd(names []string) string {
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// writeSealedLocked writes a job's sealed boxes to its file, atomically.
func (c *Coordinator) writeSealedLocked(jobID string, sealed map[string]string) error {
	if err := os.MkdirAll(c.sealedDir(), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(c.sealedDir(), 0o700)
	raw, err := json.Marshal(sealed)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.sealedDir(), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), c.sealedPath(jobID))
}

// dropSealedLocked forgets a finished job's sealed secrets.
func (c *Coordinator) dropSealedLocked(jobID string) {
	delete(c.sealedSecrets, jobID)
	_ = os.Remove(c.sealedPath(jobID))
}

// loadSealed restores the sealed secrets of jobs that haven't ended and
// removes the rest.
func (c *Coordinator) loadSealed() {
	entries, err := os.ReadDir(c.sealedDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(c.sealedDir(), name)
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || strings.HasPrefix(name, ".") {
			_ = os.Remove(path)
			continue
		}
		j, found, _ := c.store.GetJob(id)
		if !found || j.State.Terminal() {
			_ = os.Remove(path)
			continue
		}
		raw, err := os.ReadFile(path)
		var sealed map[string]string
		if err == nil {
			err = json.Unmarshal(raw, &sealed)
		}
		if err != nil || len(sealed) == 0 {
			// runJob fails the job loudly ("secret ... missing after coordinator restart; resubmit").
			fmt.Fprintf(os.Stderr, "takt: sealed secrets of job %s unreadable after restart; it will fail and ask for a resubmit\n", id)
			_ = os.Remove(path)
			continue
		}
		c.sealedSecrets[id] = sealed
	}
}
