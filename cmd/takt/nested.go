package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"

	"takt.now/takt/internal/model"
)

// jobIDEnv is the variable the worker sets in every job it runs.
const jobIDEnv = "TAKT_JOB_ID"

// insideJob is the id of the Takt job this process runs in, "" outside
// one: a takt run there (a project's bin/ci that sends its steps to Takt,
// run itself as a Takt job) runs its command in that job, which already
// holds the machine and the memory for it, instead of queueing another
// job behind it, or on a machine without a coordinator, falling back.
func insideJob() string {
	return os.Getenv(jobIDEnv)
}

// runsInOuterJob says whether j, a takt run inside a job, asks for nothing
// the outer job may lack, so it can run there: no feature (darwin,
// windows, cuda, browser: the outer job may be a Linux container), no GPU
// memory, no --with repositories or --artifact to ship and copy back, no
// --here, no --machine, no --forward, no label or seat, no --detach. Anything else submits a job of its
// own, as outside a job.
func runsInOuterJob(j model.Job, block bool) bool {
	return block && j.Isolation == "" && !j.Here && j.PinMachine == "" && len(j.Needs.Features) == 0 && j.Needs.GPUMemMB == 0 &&
		len(j.WithDirs) == 0 && len(j.Artifacts) == 0 && len(j.ForwardPorts) == 0 && len(j.Labels) == 0 && len(j.Seats) == 0
}

// runInJob runs command in dir as part of job id, the job this takt runs
// in, with env added to its own, and returns its exit code.
func runInJob(id, command, dir string, env []string, timeoutSec int, stdout, stderr io.Writer) int {
	fmt.Fprintf(stderr, "takt: inside Takt job %s, so this runs in that job, under its limits, not as a new job\n", id)
	ctx := context.Background()
	if timeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", command)
	}
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = os.Stdin
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		fmt.Fprintf(stderr, "takt: timed out after %ds\n", timeoutSec)
		return 124
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		if code := exit.ExitCode(); code > 0 {
			return code
		}
		return 1
	default:
		fmt.Fprintf(stderr, "takt: %v\n", err)
		return 127
	}
}
