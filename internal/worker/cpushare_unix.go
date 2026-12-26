//go:build !windows

package worker

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

func runShare(ctx context.Context, exe string, interactive bool) ([]byte, error) {
	mode := "jobs"
	if interactive {
		mode = "interactive"
	}
	return exec.CommandContext(ctx, exe, "worker", "cpu-share", mode).Output()
}

func cpuTime() time.Duration {
	var u syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}
