package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"golang.org/x/sys/windows"
)

// runShare runs it in a Job Object weighted as a native job's is.
func runShare(ctx context.Context, exe string, interactive bool) ([]byte, error) {
	var out bytes.Buffer
	res := runCappedProcess(ctx, fmt.Sprintf("takt-cpu-share-%d", os.Getpid()), exec.CommandContext(ctx, exe, "worker", "cpu-share", "jobs"), memBounds{}, interactive, nil, &out)
	if res.InfraError != "" {
		return nil, errors.New(res.InfraError)
	}
	return out.Bytes(), nil
}

func yieldLikeAJob(bool) error { return nil } // the Job Object does

func cpuTime() time.Duration {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
		return 0
	}
	ticks := func(t windows.Filetime) int64 { return int64(t.HighDateTime)<<32 | int64(t.LowDateTime) }
	return time.Duration(100 * (ticks(kernel) + ticks(user)))
}

func jobCores(bool) int { return runtime.NumCPU() }
