package worker

import (
	"math"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"takt.now/takt/internal/winjob"
)

var (
	kernelJobUsage = windows.NewLazySystemDLL("kernel32.dll")
	openUsageJob   = kernelJobUsage.NewProc("OpenJobObjectW")

	windowsNativeCPU struct {
		sync.Mutex
		at  time.Time
		cpu map[string]int64
	}
)

// Native jobs run in named Job Objects that the serving worker can query
// without asking the detached runner to retain or send any state.
func nativeJobsUsage() (map[string]int, map[string]float64, bool) {
	attempts, ok := nativeAttempts(func(req ExecRequest) bool { return req.Container == nil })
	if !ok || len(attempts) == 0 {
		return nil, nil, ok
	}
	windowsNativeCPU.Lock()
	defer windowsNativeCPU.Unlock()
	now := time.Now()
	seconds := now.Sub(windowsNativeCPU.at).Seconds()
	measured := !windowsNativeCPU.at.IsZero() && seconds >= 1
	memory, cpu := make(map[string]int), make(map[string]float64)
	counts := make(map[string]int64)
	for _, req := range attempts {
		name := jobObjectName(req.JobID, req.Attempt)
		for _, object := range []string{name, name + "-prepare"} {
			mb, ticks := readNativeJobObject(object)
			if mb > 0 {
				memory[req.JobID] += mb
			}
			if ticks >= 0 {
				counts[object] = ticks
				if previous, ok := windowsNativeCPU.cpu[object]; ok && measured && ticks >= previous {
					cpu[req.JobID] += math.Round(float64(ticks-previous)/1e7/seconds*10) / 10
				}
			}
		}
	}
	if windowsNativeCPU.at.IsZero() || measured {
		windowsNativeCPU.at, windowsNativeCPU.cpu = now, counts
	}
	return memory, cpu, true
}

// openJobObject opens an existing Job Object only, with query access.
func openJobObject(name string) (windows.Handle, bool) {
	const jobObjectQuery = 0x0004
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, false
	}
	handle, _, _ := openUsageJob.Call(jobObjectQuery, 0, uintptr(unsafe.Pointer(p)))
	return windows.Handle(handle), handle != 0
}

func readNativeJobObject(name string) (int, int64) {
	job, ok := openJobObject(name)
	if !ok {
		return 0, -1
	}
	defer windows.CloseHandle(job)
	var accounting struct {
		totalUser, totalKernel, periodUser, periodKernel int64
		pageFaults, processes, active, terminated        uint32
	}
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil); err != nil {
		return 0, -1
	}
	if accounting.active == 0 {
		return 0, -1
	}
	mem, err := winjob.PrivateWorkingSet(job, accounting.active)
	if err != nil {
		// An older Windows release or an inaccessible process keeps its
		// reservation. CPU accounting is still available for the job.
		mem = 0
	}
	return int((mem + (1<<20 - 1)) >> 20), accounting.totalUser + accounting.totalKernel
}
