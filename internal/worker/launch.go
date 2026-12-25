package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// An attempt's launch permission is used once. It is a file in the
// attempt's runtime directory that only one side can create: the runner,
// just before the first process the project controls (its image build and
// prepare included), or the coordinator's revoke, which wants to run the
// job again elsewhere. Whoever comes first wins, for good: after a revoke
// a runner still checking the job out, or a start request that arrives
// late, runs nothing. The file is synced to disk before anything starts, so
// the answer outlives the worker and the machine.

// LaunchVoid opens the InfraError of an attempt the coordinator took back
// before it started: nothing of the project ran.
const LaunchVoid = "this attempt was taken back before it started"

const (
	launchFile    = "launch" // launchStarted or launchVoided
	runnerFile    = "runner" // its one runner process took charge
	launchStarted = "started"
	launchVoided  = "void"
)

var errLaunchVoid = errors.New(LaunchVoid)

// createOnce creates dir/name holding what, synced to disk; it fails with
// os.ErrExist when it is there already.
func createOnce(dir, name, what string) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(what)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err // the file stays: a half-written marker counts as started
	}
	syncDir(dir)
	return nil
}

// syncDir makes a new file's name durable. Windows can't sync a directory,
// and NTFS journals the name.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// launchGate is the runner's side of an attempt's permission.
type launchGate struct {
	dir  string
	used bool
}

// launch uses the attempt's permission, once per runner however many steps
// ask. Every runner calls it right before the first process the project
// controls, and runs nothing when it fails. A job run without a runner
// directory (takt run while no coordinator answers) has no gate.
func (req *ExecRequest) launch() error {
	g := req.gate
	if g == nil || g.used {
		return nil
	}
	err := createOnce(g.dir, launchFile, launchStarted)
	if errors.Is(err, os.ErrExist) {
		return errLaunchVoid
	}
	if err != nil {
		return fmt.Errorf("record the job's start: %w", err)
	}
	g.used = true
	return nil
}

// refusedLaunch is the result of an attempt whose launch failed.
func refusedLaunch(err error) ExecResult {
	return ExecResult{ExitCode: 1, InfraError: err.Error()}
}

// launchState reads an attempt's marker. Anything but a complete void
// counts as started.
func launchState(dir string) (started, voided bool) {
	raw, err := os.ReadFile(filepath.Join(dir, launchFile))
	if os.IsNotExist(err) {
		return false, false
	}
	if err == nil && string(raw) == launchVoided {
		return false, true
	}
	return true, false
}

// RevokeResult answers revoke.
type RevokeResult struct {
	// Started: something of the project may have run in this attempt.
	Started bool `json:"started"`
	// Known: this worker has the attempt's records. An attempt it never
	// heard of was never started here, unless its records are gone.
	Known bool `json:"known"`
}

// Revoke takes back an attempt's launch permission unless it was used. An
// attempt this worker doesn't know is voided as well, so a start request
// still on its way runs nothing.
func Revoke(jobID string, attempt int) (RevokeResult, error) {
	dir := JobRuntimeDir(jobID, attempt)
	var res RevokeResult
	if _, err := os.Stat(filepath.Join(dir, "req.json")); err == nil {
		res.Known = true
	} else if _, ok := movedJob(jobID, attempt); ok {
		return RevokeResult{Started: true, Known: true}, nil // it ran in the per-user install
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return res, err
	}
	syncDir(filepath.Dir(dir))
	err := createOnce(dir, launchFile, launchVoided)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return res, err
	}
	if err != nil {
		res.Started, _ = launchState(dir)
	}
	return res, nil
}

// IsLaunchVoid says whether an attempt ended because it was taken back.
func IsLaunchVoid(infraError string) bool { return strings.HasPrefix(infraError, LaunchVoid) }
