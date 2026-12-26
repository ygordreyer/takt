package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// Interactive mode reaches the jobs that run already. On Linux the slices
// they run in do that (interactive_linux.go); elsewhere, and on a Linux
// without systemd, the worker lowers their processes themselves, and what
// it answers says how far that went.

// startsLow says whether a job that starts now starts at Interactive mode's
// priority: as this machine is set now, else as the job was sent.
func startsLow(sent bool) bool {
	if on, _, ok := storedInteractive(); ok {
		return on
	}
	return sent
}

// lowTally is what a change of the running jobs' priority came to.
type lowTally struct {
	jobs      int   // at the priority asked for now
	changed   int   // processes that weren't yet
	failed    int   // processes that aren't
	wholeJobs bool  // failed counts jobs
	err       error // why, for the last of them
}

func (t lowTally) lines(on bool) []string {
	var out []string
	is, not := "back at normal priority", "couldn't give %s normal priority again: %v"
	if on {
		is, not = "at the lowest priority now, as is whatever they start", "couldn't lower %s: %v"
	}
	if t.jobs > 0 {
		verb := "are"
		if t.jobs == 1 {
			verb = "is"
			if on {
				is = "at the lowest priority now, as is whatever it starts"
			}
		}
		out = append(out, fmt.Sprintf("%s %s %s", countOf(t.jobs, "running job"), verb, is))
	}
	if t.failed > 0 {
		what := countOf(t.failed, "process") + " of its jobs"
		if t.wholeJobs {
			what = countOf(t.failed, "job")
		}
		out = append(out, fmt.Sprintf(not, what, t.err))
	}
	if n := jobsInVMs(); n > 0 {
		out = append(out, fmt.Sprintf("%s in a VM or container: it keeps the priority it started with", countOf(n, "running job")))
	}
	if len(out) == 0 {
		out = append(out, "no job runs there now")
	}
	return out
}

func countOf(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	if what == "process" {
		return fmt.Sprintf("%d processes", n)
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// jobsInVMs counts the jobs that run in this machine's VMs, whose processes
// aren't this system's.
func jobsInVMs() int {
	if runtime.GOOS == "linux" {
		return 0
	}
	base := filepath.Dir(JobRuntimeDir("x", 0))
	entries, _ := os.ReadDir(base)
	n := 0
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		job, attempt, ok := splitAttemptKey(e.Name())
		if !ok || !isDetachedRunnerAlive(dir, job, attempt) {
			continue
		}
		var req ExecRequest
		raw, err := os.ReadFile(filepath.Join(dir, "req.json"))
		if err == nil && json.Unmarshal(raw, &req) == nil && (req.Container != nil || runsInVM(req)) {
			n++
		}
	}
	return n
}
