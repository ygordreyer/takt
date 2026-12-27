package worker

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A job that holds a seat (takt run --seat) gives it back only once none of
// its processes is left, however its run ended: a tool with one licence
// can't start while the last copy is still closing. The coordinator asks
// for that proof with the gone call, and keeps the seat until it gets it.

// GoneResult answers gone.
type GoneResult struct {
	// Gone: nothing of the attempt runs here, and nothing ever will.
	Gone bool `json:"gone"`
	// Known: this worker has the attempt's records.
	Known bool `json:"known"`
	// Left says what is still there, or why there is no proof.
	Left string `json:"left,omitempty"`
}

// treeFile is where the runner of a job that holds a seat keeps the boot it
// runs in, and on Unix every process it saw the job start.
const treeFile = "tree"

// goneGrace is how long gone lets an attempt's last processes end by
// themselves, and how long it waits after it stopped them.
const goneGrace = 2 * time.Second

// AttemptGone says whether an attempt that is over left nothing behind, and
// takes its seat locks away once it is certain.
func AttemptGone(jobID string, attempt int) (GoneResult, error) {
	res, err := processesGone(jobID, attempt)
	if err == nil && res.Gone {
		if err := letGoSeatLocks(JobRuntimeDir(jobID, attempt), AttemptKey(jobID, attempt)); err != nil {
			res.Gone, res.Left = false, err.Error()
		}
	}
	return res, err
}

// processesGone says whether nothing of an attempt runs any more. An
// attempt that never launched is voided, so it never will. Processes still
// there after a moment are stopped, as those of a cancelled job are.
func processesGone(jobID string, attempt int) (GoneResult, error) {
	launched, err := Revoke(jobID, attempt)
	if err != nil {
		return GoneResult{}, err
	}
	if !launched.Started {
		return GoneResult{Gone: true, Known: launched.Known}, nil
	}
	res := GoneResult{Known: true}
	dir := JobRuntimeDir(jobID, attempt)
	raw, err := os.ReadFile(filepath.Join(dir, treeFile))
	if err != nil {
		res.Left = "no record of its processes: " + err.Error()
		return res, nil
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	then, ok := strings.CutPrefix(first, "boot ")
	if !ok {
		res.Left = "the record of its processes is broken"
		return res, nil
	}
	if now := bootID(); now != "" && then != "" && now != then {
		res.Gone = true // the machine restarted since
		return res, nil
	}
	left := func(wait time.Duration) string {
		for end := time.Now().Add(wait); ; time.Sleep(200 * time.Millisecond) {
			what := attemptLeft(dir, jobID, attempt)
			if what == "" || time.Now().After(end) {
				return what
			}
		}
	}
	if left(goneGrace) != "" {
		_ = StopAttempt(jobID, attempt)
		killLeft(dir, jobID, attempt)
	}
	res.Left = left(goneGrace)
	res.Gone = res.Left == ""
	return res, nil
}

// attemptLeft says what of an attempt still runs here, or why that can't
// be told; "" is proof that nothing does.
func attemptLeft(dir, jobID string, attempt int) string {
	if what := processesLeft(dir, jobID, attempt); what != "" {
		return what
	}
	return containersLeft(dir, jobID, attempt)
}

// attemptEnv marks every process of a job that holds a seat, so one that
// left the job's process tree is still found.
func attemptEnv(jobID string, attempt int) string {
	return "TAKT_ATTEMPT=" + AttemptKey(jobID, attempt)
}

// startTree records the boot an attempt runs in, before anything of it
// starts. Without that record its seat is never proven free.
func startTree(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, treeFile), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("boot " + bootID() + "\n")
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	syncDir(dir)
	return err
}
