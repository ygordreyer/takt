package worker

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"takt.now/takt/internal/winjob"
)

// probeUnused is 0 where what is available falls as programs grow.
func probeUnused() int { return 0 }

var (
	createMemoryNotification = kernel32.NewProc("CreateMemoryResourceNotification")
	queryMemoryNotification  = kernel32.NewProc("QueryMemoryResourceNotification")

	// lowMemory is the object Windows signals while physical memory is
	// low, the point from which it trims programs and pages them out.
	lowMemory = sync.OnceValue(func() uintptr {
		h, _, _ := createMemoryNotification.Call(0) // LowMemoryResourceNotification
		return h
	})
)

// memPressureNow is Machine.MemPressure. How much Windows can still commit
// is a ceiling of its own (Machine.CommitAvailMB).
func memPressureNow() string {
	var low int32
	h := lowMemory()
	if h == 0 {
		return ""
	}
	if ok, _, _ := queryMemoryNotification.Call(h, uintptr(unsafe.Pointer(&low))); ok == 0 || low == 0 {
		return ""
	}
	return "critical"
}

// memBounds is a job's memory as a Job Object is given it.
type memBounds struct {
	limitMB int
	growth  memGrowth
}

func memBoundsOf(req ExecRequest) memBounds {
	return memBounds{limitMB: max(req.MemMB, req.MemLimitMB), growth: growthOf(req)}
}

// attemptsHeldMB is what the job of each runtime directory uses, measured as
// its own runner does.
func attemptsHeldMB(attempts map[string]ExecRequest) (map[string]int, bool) {
	held := map[string]int{}
	for dir, req := range attempts {
		if job, ok := openJobObject(jobObjectName(req.JobID, req.Attempt)); ok {
			held[dir] = jobCommitMB(job)
			_ = windows.CloseHandle(job)
		}
	}
	return held, true
}

// jobCommitMB is what the processes of job have committed now, in MB: what
// its limit counts (JobObjectMemoryUsageInformation), or, from a Windows
// that doesn't say, the memory they hold.
func jobCommitMB(job windows.Handle) int {
	const jobObjectMemoryUsageInformation = 28
	var info struct{ JobMemory, PeakJobMemoryUsed uint64 }
	if err := windows.QueryInformationJobObject(job, jobObjectMemoryUsageInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil || info.JobMemory == 0 {
		held, err := winjob.PrivateWorkingSet(job, 1024)
		if err != nil {
			return 0
		}
		return int(held >> 20)
	}
	return int(info.JobMemory >> 20)
}
