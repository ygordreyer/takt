//go:build !windows

package worker

import (
	"context"
	"os/exec"
)

// runCPUCheck runs a process that does nothing under what a native job's
// command runs under.
func runCPUCheck(ctx context.Context, interactive bool) error {
	argv := append(plainPriorityArgv(interactive), "true")
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Run()
}
