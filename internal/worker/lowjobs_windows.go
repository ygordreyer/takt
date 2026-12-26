package worker

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// On Windows a job's processes, whenever they start, are in its Job Object,
// whose share of the CPU is weighed: the lowest weight in Interactive mode,
// no weight of its own otherwise. The user that made it may do both.

// cpuRate is JOBOBJECT_CPU_RATE_CONTROL_INFORMATION.
type cpuRate struct{ ControlFlags, Weight uint32 }

// weighJob gives job the lowest weight (1 of 9; others run at 5): it yields
// the CPU to the person's apps under contention, and uses it all when idle.
// With low off it takes that back.
func weighJob(job windows.Handle, low bool) error {
	var rate cpuRate
	if low {
		rate = cpuRate{cpuRateControlEnable | cpuRateControlWeightBased, 1}
	}
	_, err := windows.SetInformationJobObject(job, jobObjectCPURateControlInformation, uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate)))
	return err
}

// weighedLow reads back whether job has the lowest weight.
func weighedLow(job windows.Handle) (bool, error) {
	var rate cpuRate
	err := windows.QueryInformationJobObject(job, jobObjectCPURateControlInformation, uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate)), nil)
	return rate.ControlFlags&cpuRateControlEnable != 0 && rate.Weight == 1, err
}

func applyInteractiveOS(on bool) []string {
	const jobObjectSetAttributes, jobObjectQuery = 0x0002, 0x0004
	t := lowTally{wholeJobs: true}
	dirs, _ := os.ReadDir(filepath.Dir(JobRuntimeDir("x", 0)))
	for _, d := range dirs {
		id, attempt, ok := splitAttemptKey(d.Name())
		if !ok {
			continue
		}
		found, failed := false, false
		for _, name := range []string{jobObjectName(id, attempt), jobObjectName(id, attempt) + "-prepare"} {
			p, err := windows.UTF16PtrFromString(name)
			if err != nil {
				continue
			}
			h, _, err := openUsageJob.Call(jobObjectSetAttributes|jobObjectQuery, 0, uintptr(unsafe.Pointer(p)))
			if h == 0 {
				if err != windows.ERROR_FILE_NOT_FOUND {
					failed, t.err = true, err
				}
				continue
			}
			found = true
			job := windows.Handle(h)
			err = weighJob(job, on)
			if low, qerr := weighedLow(job); err == nil && qerr == nil && low != on {
				err = windows.ERROR_INVALID_STATE
			}
			if err != nil {
				failed, t.err = true, err
			}
			windows.CloseHandle(job)
		}
		switch {
		case failed:
			t.failed++
		case found:
			t.jobs++
		}
	}
	return t.lines(on)
}
