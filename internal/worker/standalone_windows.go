package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"

	"takt.now/takt/internal/paths"
)

// standaloneChildEnv marks the worker runWithoutWindow started.
const standaloneChildEnv = "TAKT_STANDALONE_CHILD"

// runWithoutWindow runs args in a takt of its own when this process has no
// console: the windowless build (takt-worker.exe), or takt.exe started
// detached. Every console program such a process starts (git, cmd.exe)
// would open a window. The child has a console with no window, which all it
// starts shares; its output goes to worker.log in the worker's folder. It
// ends with this process, and running jobs leave its Job Object and run on.
func runWithoutWindow(args []string) (code int, ran bool) {
	if cp, _ := windows.GetConsoleCP(); cp != 0 || os.Getenv(standaloneChildEnv) != "" {
		return 0, false
	}
	logPath := filepath.Join(paths.Standalone(), "worker.log")
	self, err := os.Executable()
	if err != nil {
		appendLog(logPath, fmt.Sprintf("takt worker standalone: %v\n", err))
		return 1, true
	}
	exe := filepath.Join(filepath.Dir(self), "takt.exe") // the windowless build can't have a console
	if !haveFile(exe) {
		appendLog(logPath, fmt.Sprintf("takt worker standalone: no %s: keep takt.exe beside the windowless build\n", exe))
		return 1, true
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err == nil {
		defer windows.CloseHandle(job)
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
		_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	}
	if err != nil {
		appendLog(logPath, fmt.Sprintf("takt worker standalone: job object: %v\n", err))
		return 1, true
	}
	if err := os.Setenv(standaloneChildEnv, "1"); err != nil {
		return 1, true
	}
	code = superviseOnce(exe, args, logPath, job, nil)
	if code < 0 {
		code = 1
	}
	return code, true
}
