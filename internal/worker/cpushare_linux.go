package worker

import (
	"runtime"
	"syscall"
)

func yieldLikeAJob(interactive bool) error {
	nice := 10
	if interactive {
		nice = 19
	}
	return syscall.Setpriority(syscall.PRIO_PROCESS, 0, nice)
}

func jobCores(bool) int { return runtime.NumCPU() }
