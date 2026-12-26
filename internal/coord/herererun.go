package coord

import (
	"fmt"
	"os"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/worker"
)

// hereNotRerun is the reason a --here job that failed for an
// infrastructure reason on machine ends with, instead of running again.
func hereNotRerun(machine, reason string) string {
	const notRerun = "it was not rerun because --here jobs may have side effects; run it again yourself if that is safe"
	if reason == worker.RunnerGone {
		return fmt.Sprintf("the job's runner on %s ended without a result (its worker restarted, or the runner was stopped); %s", machine, notRerun)
	}
	return fmt.Sprintf("infra failure: %s; %s", reason, notRerun)
}

// appendJobLog adds a line from Takt to the end of a job's log.
func appendJobLog(path, line string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(joblog.Notes(f), "\ntakt: %s\n", line)
	_ = f.Close()
}
