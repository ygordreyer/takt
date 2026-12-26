package worker

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// macOS: a process is low in the background state (setpriority
// PRIO_DARWIN_BG, as taskpolicy -b -p sets it): the efficiency cores, and
// throttled disk and network. Its user may take it back, which nice doesn't
// allow, and what it starts inherits it. A job's own choice to run in the
// background is another flag, left alone.
const (
	prioDarwinProcess = 4
	prioDarwinBG      = 0x1000
)

func lowsProcesses() bool { return true }

func setLow(pid int, on bool) error {
	prio := 0
	if on {
		prio = prioDarwinBG
	}
	return syscall.Setpriority(prioDarwinProcess, pid, prio)
}

func isLow(pid int) bool {
	const pidTBSDInfo, flagExtDarwinBG = 3, 0x10000
	var info [136]byte // struct proc_bsdinfo, its flags first
	n, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, procCallPIDInfo, uintptr(pid), pidTBSDInfo, 0,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	return errno == 0 && n >= 4 && *(*uint32)(unsafe.Pointer(&info))&flagExtDarwinBG != 0
}

func applyInteractiveOS(on bool) []string { return setJobsLow(on).lines(on) }
