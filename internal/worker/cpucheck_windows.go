package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// runCPUCheck runs a process that does nothing in a Job Object weighted as
// a native job's is.
func runCPUCheck(ctx context.Context, interactive bool) error {
	res := runCappedProcess(ctx, fmt.Sprintf("takt-cpu-check-%d", os.Getpid()), exec.Command("cmd.exe", "/d", "/c", "exit 0"), memBounds{}, interactive, nil, io.Discard)
	if res.InfraError != "" {
		return errors.New(res.InfraError)
	}
	return nil
}
