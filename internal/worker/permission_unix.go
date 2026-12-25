//go:build !windows

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

const windowsHost = false

// starter is what a job's own process runs first: it asks and waits, then
// becomes the command. A person's --here job runs as them, who can't write
// here, so its runner asks before it starts anything.
func (req *ExecRequest) starter() ([]string, error) {
	g := req.gate
	if g == nil || !g.asks || g.used || req.runAs != "" {
		return nil, nil
	}
	exe, err := workerExecutable()
	if err != nil {
		return nil, err
	}
	return []string{exe, "worker", "start-job", g.dir, strconv.Itoa(g.runner), "--"}, nil
}

// settleStarter gives the result of a job whose process ended without
// having started its command.
func (req *ExecRequest) settleStarter(ctx context.Context, res *ExecResult) {
	if ctx.Err() != nil {
		return // it was stopped, and says so
	}
	started, voided := launchState(req.gate.dir)
	switch {
	case started:
	case voided:
		*res = refusedLaunch(errLaunchVoid)
	default:
		_ = createOnce(req.gate.dir, launchFile, launchVoided)
		*res = ExecResult{ExitCode: 1, InfraError: fmt.Sprintf("the command couldn't be started (exit %d)", res.ExitCode)}
	}
}

// runStartJob is `takt worker start-job <dir> <runner pid> -- <command>`.
func runStartJob(args []string) int {
	if len(args) < 4 || args[2] != "--" {
		fmt.Fprintln(os.Stderr, "usage: takt worker start-job <job dir> <runner pid> -- <command>")
		return 2
	}
	runner, err := strconv.Atoi(args[1])
	if err != nil {
		return 2
	}
	argv := args[3:]
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "takt:", err)
		return 127
	}
	g := launchGate{dir: args[0], asks: true}
	orphaned := func() bool { return os.Getppid() != runner }
	if err := g.await(context.Background(), orphaned); err != nil {
		return 1
	}
	if orphaned() {
		return 1
	}
	if err := g.start(); err != nil {
		return 1
	}
	err = syscall.Exec(path, argv, os.Environ())
	fmt.Fprintln(os.Stderr, "takt:", err)
	return 126
}
