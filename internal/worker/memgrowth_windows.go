package worker

import (
	"unsafe"

	"golang.org/x/sys/windows"

	"takt.now/takt/internal/winjob"
)

// probeUnused is 0 where what is available falls as programs grow.
func probeUnused(int) int { return 0 }

// memBounds is a job's memory as a Job Object is given it.
type memBounds struct {
	limitMB int
	growth  memGrowth
}

func memBoundsOf(req ExecRequest) memBounds {
	return memBounds{limitMB: max(req.MemMB, req.MemLimitMB), growth: growthOf(req)}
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
