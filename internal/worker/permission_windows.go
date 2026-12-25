package worker

import (
	"fmt"
	"os"
)

const windowsHost = true

// hostJobEnv is the environment a job run on this machine itself starts
// from, before what it brings.
func hostJobEnv() []string { return jobEnv(withoutWrapper(os.Environ()), nil) }

// runStartJob: a Windows job's process is made suspended, and runs once its
// runner has the permission (runCappedProcess).
func runStartJob([]string) int {
	fmt.Fprintln(os.Stderr, "takt worker start-job doesn't run on Windows")
	return 2
}
