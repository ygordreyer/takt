package coord

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"takt.now/takt/internal/container"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// A job identical to one already queued or running attaches to it instead
// of running again: it shares that job's run, its result and its
// artifacts, which its own client writes into its own checkout. Identical
// means the same code (GitCommit, the snapshot of the submitter's working
// tree, uncommitted and untracked files included), run the same way: the
// same command, in the same subdirectory, with the same prepare step,
// features, environment, Windows image and artifact patterns, and the same
// snapshots of the repositories it builds against (--with) in the same
// places.

// dedupeKey is what makes two jobs one run, or "" when j never shares one:
// without a snapshot there is no code identity, and a --here job runs in
// its own working directory as it is.
func dedupeKey(j model.Job) string {
	if j.Command == "" || j.GitCommit == "" || j.Here {
		return ""
	}
	arts := slices.Clone(j.Artifacts)
	slices.Sort(arts)
	arts = slices.Compact(arts)
	key := strings.Join([]string{
		j.Command,
		j.GitCommit,
		j.PrepareCmd,
		j.Canary,
		strings.Join(j.Needs.Features, ","),
		strings.Join(j.Env, "\x01"),
		filepath.ToSlash(filepath.Clean("/" + j.WorkSubdir)),
		strings.Join(arts, "\x01"),
	}, "\x00")
	if j.WindowsDeclared() { // another Windows image is another run
		key += "\x00" + j.WindowsSetup + "\x00" + strings.Join(j.WindowsEnv, "\x01")
	}
	// A machine default lives outside the snapshot: two submitters, or one
	// whose default changed, may pick different containers for the same code.
	if c := j.Container; container.IsMachineDefault(c) {
		// What the default sets; encoding/json writes Env's keys sorted.
		spec, _ := json.Marshal([]any{c.Source, c.Image, c.User, c.GPU, c.Env})
		key += "\x00default\x00" + string(spec)
	}
	if len(j.Labels) > 0 { // its run goes where these are accepted
		key += "\x00labels\x00" + strings.Join(j.Labels, ",")
	}
	if len(j.Seats) > 0 {
		key += "\x00seats\x00" + model.SeatWords(j.Seats)
	}
	if j.RunsOnce() { // never shares the run of a job that may repeat it
		key += "\x00rerun\x00" + j.Rerun
	}
	if len(j.With) > 0 { // the code it builds against, and where it sits
		key += "\x00with\x00" + j.RepoPath
		for _, w := range j.With {
			key += "\x00" + w.Path + "\x01" + w.Commit
		}
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// checkWith refuses a job whose --with repositories a worker couldn't
// place safely: names that leave the coordinator's repos directory or the
// job's root. A --here job runs where it is, so it drops them.
func checkWith(j *model.Job) error {
	if j.Here || j.SnapshotRef == "" {
		// The repositories are where they are already; the job still
		// learns where (TAKT_WITH_<NAME>), as in any other job.
		j.With, j.RepoPath = nil, ""
		for _, d := range j.WithDirs {
			if !filepath.IsAbs(d) && j.WorkDir != "" {
				d = filepath.Join(j.WorkDir, d)
			}
			j.Env = append(j.Env, model.WithEnvName(filepath.ToSlash(filepath.Clean(d)))+"="+filepath.Clean(d))
		}
		return nil
	}
	beside := false
	for _, w := range j.With {
		beside = beside || !w.Submodule
	}
	if !beside {
		j.RepoPath = "" // no other repository, or only submodules: the checkout is the job's root
	} else if !gitship.ValidPlace(j.RepoPath) {
		return fmt.Errorf("bad place %q for the job's checkout", j.RepoPath)
	}
	places := map[string]bool{j.RepoPath: true}
	for _, w := range j.With {
		// a submodule sits inside the job's checkout, any other repository beside it
		inside := !w.Submodule || j.RepoPath == "" || strings.HasPrefix(w.Path, j.RepoPath+"/")
		if !gitship.ValidRepoID.MatchString(w.RepoID) || !gitship.ValidSnapRef.MatchString(w.SnapshotRef) ||
			!gitship.ValidPlace(w.Path) || places[w.Path] || !inside {
			return fmt.Errorf("bad --with repository %q at %q", w.RepoID, w.Path)
		}
		places[w.Path] = true
	}
	return nil
}

// attachReason says, in the attached job's reason and to its submitter,
// which job it shares and where that one came from. It names no state:
// the reason stays on the job while the shared one goes from queued to
// running, and "already queued" read as stale once it had started.
func attachReason(dup model.Job) string {
	s := "identical to job " + dup.ID
	if dup.WorkDir != "" {
		s += ", submitted from " + dup.WorkDir
		if dup.Submitter != "" {
			s += " on " + dup.Submitter
		}
	}
	return s + "; sharing its result and artifacts"
}

// attachedToLocked are the jobs still waiting on the run of job id.
func (c *Coordinator) attachedToLocked(id string) []model.Job {
	active, _ := c.store.ListJobsByStates(model.StateQueued, model.StateRunning)
	var out []model.Job
	for _, j := range active {
		if j.AttachedTo == id {
			out = append(out, j)
		}
	}
	slices.SortStableFunc(out, func(a, b model.Job) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// releaseAttachedLocked frees the jobs attached to orig, which ended
// without a result to share (cancelled, or failed before it ran): the
// first runs on its own and the others attach to it, so each submitter
// still gets the run it asked for.
func (c *Coordinator) releaseAttachedLocked(orig model.Job) {
	attached := c.attachedToLocked(orig.ID)
	if len(attached) == 0 {
		return
	}
	if lead := attached[0]; lead.RunsOnce() && sharedRunUsed(orig) {
		c.interruptAttachedLocked(orig)
		return
	}
	why := "job " + orig.ID + " it shared ended (" + orig.Reason + ")"
	lead := attached[0]
	lead.AttachedTo = ""
	lead.State = model.StateQueued
	lead.Machine, lead.VM = "", ""
	lead.LogPath = filepath.Join(c.logsDir, lead.ID+".log")
	lead.Reason = why + "; running it on its own"
	_ = c.store.SaveJob(lead)
	for _, aj := range attached[1:] {
		aj.AttachedTo = lead.ID
		aj.State = model.StateQueued
		aj.Machine, aj.VM = "", ""
		aj.LogPath = lead.LogPath
		aj.Reason = why + "; " + attachReason(lead)
		_ = c.store.SaveJob(aj)
	}
	c.triggerTick()
}

// endAttachedLocked ends the jobs attached to orig as orig ended, when its
// run would end theirs the same way (it ran out of its time).
func (c *Coordinator) endAttachedLocked(orig model.Job) {
	for _, aj := range c.attachedToLocked(orig.ID) {
		aj.State = orig.State
		aj.ExitCode = orig.ExitCode
		aj.WasteCause = orig.WasteCause
		aj.Reason = orig.Reason + " (in job " + orig.ID + ", whose run it shared)"
		aj.StartedAt = orig.StartedAt
		aj.EndedAt = orig.EndedAt
		_ = c.store.SaveJob(aj)
		go c.notifyWaiters(aj)
	}
}

// shareArtifacts gives attached job aj the artifacts of the run it shared,
// as if it had made them: kept under its own id for its client to write
// into its own checkout, or written there by a coordinator that runs as
// the submitter (keepsArtifacts).
func (c *Coordinator) shareArtifacts(aj model.Job, archive string) error {
	if archive == "" || len(aj.Artifacts) == 0 || aj.Here || aj.WorkDir == "" {
		return nil
	}
	if c.keepsArtifacts(aj) {
		_, err := c.keepArtifacts(aj.ID, archive)
		return err
	}
	if st, err := os.Stat(aj.WorkDir); err != nil || !st.IsDir() {
		return fmt.Errorf("%s isn't a folder here", aj.WorkDir)
	}
	_, err := writeArtifacts(aj.WorkDir, archive)
	return err
}
