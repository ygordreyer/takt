package worker

import (
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// yieldLikeAJob gives this process a native job's priority.
func yieldLikeAJob(interactive bool) error {
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, 10); err != nil || !interactive {
		return err
	}
	return setLow(os.Getpid(), true)
}

// jobCores is how many cores jobs can get here. macOS runs what is in the
// background on Apple silicon's efficiency cores only.
func jobCores(interactive bool) int {
	if levels, err := unix.SysctlUint32("hw.nperflevels"); interactive && err == nil && levels > 1 {
		if n, err := unix.SysctlUint32("hw.perflevel1.logicalcpu"); err == nil && n > 0 {
			return int(n)
		}
	}
	return runtime.NumCPU()
}
