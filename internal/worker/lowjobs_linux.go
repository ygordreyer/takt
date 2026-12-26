package worker

import (
	"fmt"
	"syscall"
)

// A Linux without systemd has no slices to weigh jobs by: their processes
// get nice 19 as the mode goes on. Only a privileged user may lower a nice
// value again, so when it goes off they keep it, and the answer says so.
const (
	plainNice    = 10
	plainNiceLow = 19
)

// lowsProcesses: a job here starts under nice already (plainPriorityArgv).
func lowsProcesses() bool { return false }

func setLow(pid int, on bool) error {
	nice := plainNice
	if on {
		nice = plainNiceLow
	}
	err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice)
	if !on && (err == syscall.EACCES || err == syscall.EPERM) {
		return fmt.Errorf("Linux lets only a privileged user raise a priority (%w), so they keep the lowest until they end; jobs that start from now on have the normal one", err)
	}
	return err
}

func isLow(pid int) bool {
	raw, err := syscall.Getpriority(syscall.PRIO_PROCESS, pid)
	return err == nil && 20-raw == plainNiceLow // the call answers 20 minus nice
}
