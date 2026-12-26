package worker

import (
	"fmt"
	"os"

	"takt.now/takt/internal/model"
)

// RunCLI is `takt worker <command>`: the worker service and the processes
// it starts apart from itself. None is for people to type, apart from the
// Windows image tools; the coordinator's calls run inside `serve` (calls.go).
func RunCLI(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: takt worker join|serve (the rest is Takt's own plumbing)")
		return 2
	}
	switch args[0] {
	case "join": // the install line runs it
		return runJoin(args[1:])
	case "serve": // the worker service
		return runServe()
	case "standalone": // a worker in the foreground, from one folder
		return runStandalone(args[1:])
	case "supervise": // what Windows' Scheduled Task runs: keeps serve running
		return runSupervise(args[1:])
	case "service": // what a Windows system install's services run: the same, under the SCM
		return runService(args[1:])
	case "ephemeral": // a Windows job's VM, serving that job only
		return runEphemeral(args[1:])
	case "run-detached": // a job's runner, which outlives the worker
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "usage: takt worker run-detached <job dir>")
			return 2
		}
		return RunDetached(args[1])
	case "start-job": // a job's process, until the coordinator lets its command start (permission_unix.go)
		return runStartJob(args[1:])
	case "cpu-share": // keeps busy for a moment and prints how much of a processor it got (cpushare.go)
		return runCPUShare(args[1:])
	case "push-image": // pushes a built image in the background
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "usage: takt worker push-image <request file>")
			return 2
		}
		return runPushImage(args[1])
	case "vm-container": // inside a Mac's Linux VM
		return runVMContainer()
	case "here-shell": // a --here job, as its person, under sudo (here_unix.go)
		return runHereShell(args[1:])
	case "job-shell": // a wrapped Windows job's cmd.exe (wrapper_windows.go)
		return runJobShell(args[1:])
	case "tidy-disk": // inside a Mac's Linux VM or a Windows machine's WSL distro
		return runTidyDiskCLI(args[1:])
	case "windows-image":
		return runWindowsImageCLI(args[1:])
	case "windows-run":
		return runWindowsRunCLI(args[1:])
	case "prepare-windows": // the join line's installer: what a Windows machine's jobs and VMs need
		PrepareWindows(os.Stdout)
		return 0
	case "sleep": // Windows: suspends, in a process apart from the worker (sleep_windows.go)
		return suspendNow()
	case "version": // older workers check a fetched canary build with it
		fmt.Println(model.BuildVersion)
		return 0
	case "refresh-probe-cache": // older workers' leftover: the probe needs no cache now
		return 0
	}
	fmt.Fprintf(os.Stderr, "takt worker: unknown command %q\n", args[0])
	return 2
}
