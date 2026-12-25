package worker

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processesAbove is this process alone: Windows shows no other's
// environment, and a job's processes can't leave its Job Object
// (attemptsHolding).
func processesAbove() []above { return []above{{env: os.Environ()}} }

var (
	procOpenJobObject  = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenJobObjectW")
	procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")
)

// attemptsHolding names the attempts whose Job Object holds this process.
func attemptsHolding() []string {
	var out []string
	dirs, _ := os.ReadDir(filepath.Dir(JobRuntimeDir("job", 0)))
	for _, d := range dirs {
		if holds(d.Name()) || holds(d.Name()+"-prepare") {
			out = append(out, d.Name())
		}
	}
	return out
}

// holds says whether the Job Object of key holds this process.
func holds(key string) bool {
	const jobObjectQuery = 0x0004
	name, err := windows.UTF16PtrFromString(`Local\takt-job-` + key)
	if err != nil {
		return false
	}
	h, _, _ := procOpenJobObject.Call(jobObjectQuery, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return false
	}
	defer windows.CloseHandle(windows.Handle(h))
	var in int32
	ok, _, _ := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), h, uintptr(unsafe.Pointer(&in)))
	return ok != 0 && in != 0
}
