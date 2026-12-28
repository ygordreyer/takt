package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// SubmitRequest wraps model.Job with in-memory sealed secrets (never persisted).
type SubmitRequest struct {
	model.Job
	SealedSecrets map[string]string `json:"sealed_secrets,omitempty"`
	// SupersedeKey is what a takt from before --supersede was removed may
	// still send. Accepted so the submit isn't refused, and ignored.
	SupersedeKey string `json:"supersede_key,omitempty"`
}

// shipBundle sends the worker a git bundle of j's snapshot (and the default
// branch beside it) from the coordinator's bare repo, into its mirror.
func (c *Coordinator) shipBundle(ctx context.Context, m model.Machine, j model.Job) error {
	refs := []string{j.SnapshotRef}
	if j.BaseRef != "" {
		refs = append(refs, j.BaseRef)
	}
	if err := c.shipRepo(ctx, m, j, j.RepoID, refs); err != nil {
		return err
	}
	// Each repository it builds against (--with) goes to its own mirror there.
	for _, w := range j.With {
		if err := c.shipRepo(ctx, m, j, w.RepoID, []string{w.SnapshotRef}); err != nil {
			return fmt.Errorf("--with %s: %w", w.Path, err)
		}
	}
	return nil
}

// shipRepo sends refs of the coordinator's store of repoID to m's mirror:
// only the commits the mirror lacks, and no bundle at all when it has them
// (a follow-up job of a snapshot it ran, a base branch it got before).
func (c *Coordinator) shipRepo(ctx context.Context, m model.Machine, j model.Job, repoID string, refs []string) error {
	// One bundle of a repository to a machine at a time: jobs of one
	// repository often start on one machine together, and each would
	// bundle the same commits. The next asks for the mirror's haves once
	// the one before it is in, so it reuses what that one sent.
	turn, _ := c.shipTurns.LoadOrStore(repoID+"\x00"+m.Name, make(chan struct{}, 1))
	select {
	case turn.(chan struct{}) <- struct{}{}:
		defer func() { <-turn.(chan struct{}) }()
	case <-ctx.Done():
		return ctx.Err()
	}
	r := c.remoteForJob(m, j)
	haves, err := r.MirrorHaves(ctx, repoID)
	if err != nil {
		if link.LinkFailed(err) {
			return err
		}
		// A worker from before mirror-haves: the whole history, as it
		// always got.
		return c.streamBundle(ctx, repoID, refs, nil, func(bundle io.Reader) error {
			if err := r.ReceiveBundle(ctx, repoID, bundle); err != nil {
				return fmt.Errorf("unbundle on %s: %w", m.Name, err)
			}
			return nil
		})
	}
	store := filepath.Join(c.stateDir, "repos", repoID+".git")
	var known, need, set []string
	for _, ref := range refs {
		sha, err := gitship.RefCommit(store, ref)
		if err != nil {
			return err
		}
		k, has, err := gitship.BundleBase(store, sha, haves)
		if err != nil {
			return err
		}
		known = k
		if !has {
			need = append(need, ref)
		}
		set = append(set, ref+"="+sha)
	}
	send := func(known, need []string) error {
		if len(need) == 0 {
			return r.ReceiveSnapshot(ctx, repoID, set, http.NoBody)
		}
		return c.streamBundle(ctx, repoID, need, known, func(bundle io.Reader) error {
			return r.ReceiveSnapshot(ctx, repoID, set, bundle)
		})
	}
	err = send(known, need)
	if err != nil && len(known) > 0 && !link.LinkFailed(err) && ctx.Err() == nil {
		// The mirror lost what it said it had (its disk tidied away
		// meanwhile): once more with the whole history.
		err = send(nil, refs)
	}
	if err != nil {
		return fmt.Errorf("unbundle on %s: %w", m.Name, err)
	}
	return nil
}

// streamBundle hands send a bundle of refs of the store of repoID, minus
// what known reach, as git writes it: never whole in the coordinator's
// memory, where a big repository's history is gigabytes. If git fails part
// way, the stream breaks and the worker discards what it got; git's error
// is the one returned.
func (c *Coordinator) streamBundle(ctx context.Context, repoID string, refs, known []string, send func(io.Reader) error) error {
	store := filepath.Join(c.stateDir, "repos", repoID+".git")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := shipBundleWriter(ctx, store, refs, known, pw)
		_ = pw.CloseWithError(err)
		written <- err
	}()
	err := send(pr)
	_ = pr.CloseWithError(errors.New("the worker stopped reading the bundle"))
	cancel() // git stops, if the worker stopped reading early
	gitErr := <-written
	if gitErr != nil && (err == nil || !gitship.CutOff(gitErr)) {
		return fmt.Errorf("create bundle: %w", gitErr)
	}
	return err
}

// shipBundleWriter is gitship.WriteStoreBundle; tests make git fail.
var shipBundleWriter = gitship.WriteStoreBundle

// collectArtifacts gets j's declared artifact paths/globs from the worker's
// job checkout and writes them into the submitter's WorkDir, or keeps them
// for the submitter's client to write (keepsArtifacts; kept is true then).
// archive is the file the tarball is in, for the jobs attached to j
// (shareArtifacts), "" when nothing came back; the caller removes it.
func (c *Coordinator) collectArtifacts(ctx context.Context, m model.Machine, j model.Job) (files []string, kept bool, archive string, err error) {
	if len(j.Artifacts) == 0 || j.WorkDir == "" {
		return nil, false, "", nil
	}
	if j.Here {
		return nil, false, "", nil // it ran in WorkDir, so its files are already in place
	}
	// The worker sends matching files back as a gzipped tar.
	repoID, jobID := "", ""
	if j.SnapshotRef != "" && j.RepoID != "" {
		repoID, jobID = j.RepoID, j.ID
	}
	archive, err = c.newArchive(func(out io.Writer) error {
		return c.remoteFor(m).CollectArtifacts(ctx, repoID, jobID, j.WorkDir, workerArtifactPatterns(j), out)
	})
	if err != nil {
		return nil, false, "", fmt.Errorf("collect artifacts from %s: %w", m.Name, err)
	}
	if archive, err = c.artifactsFromSubmitDir(j, archive); err != nil {
		return nil, false, "", fmt.Errorf("artifacts from %s: %w", m.Name, err)
	}
	if archive == "" {
		return nil, false, "", nil
	}
	if c.keepsArtifacts(j) {
		files, err := c.keepArtifacts(j.ID, archive)
		return files, true, archive, err
	}
	files, err = writeArtifacts(j.WorkDir, archive)
	return files, false, archive, err
}

// writeArtifact puts an artifact the job made at rel under destRoot,
// copying its body from r.
func writeArtifact(destRoot, rel string, r io.Reader) error {
	dst := filepath.Join(destRoot, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
