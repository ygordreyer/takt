//go:build !windows

package worker

import (
	"context"
	"os/exec"
	"runtime"
)

// runCPUCheck runs a process that does nothing under what a native job's
// command runs under.
func runCPUCheck(ctx context.Context, interactive bool) error {
	argv := append(plainPriorityArgv(interactive), "true")
	if interactive && runtime.GOOS == "darwin" {
		if tp, err := exec.LookPath("taskpolicy"); err == nil {
			argv = append([]string{tp, "-b"}, argv...)
		}
	}
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Run()
}
