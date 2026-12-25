// Package winjob reads resident memory without counting shared pages twice.
package winjob

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

var processMemory = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

func PrivateWorkingSet(job windows.Handle, count uint32) (uint64, error) {
	pids, err := ProcessIDs(job, count)
	if err != nil {
		return 0, err
	}
	var bytes uint64
	for _, pid := range pids {
		workingSet, err := ProcessWorkingSet(pid)
		if err != nil {
			return 0, err
		}
		bytes += uint64(workingSet)
	}
	return bytes, nil
}

// ProcessIDs lists the processes of a Job Object, those of the jobs nested
// in it included; count is how many to expect.
func ProcessIDs(job windows.Handle, count uint32) ([]uint32, error) {
	headerWords := int(8 / unsafe.Sizeof(uintptr(0)))
	// The first two DWORDs hold assigned and listed process counts.
	for {
		data := make([]uintptr, int(count)+headerWords)
		header := (*[2]uint32)(unsafe.Pointer(&data[0]))
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&data[0])), uint32(len(data))*uint32(unsafe.Sizeof(data[0])), nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) && header[0] > count {
			count = header[0]
			continue
		}
		if err != nil {
			return nil, err
		}
		if header[1] > count {
			return nil, windows.ERROR_MORE_DATA
		}
		pids := make([]uint32, 0, header[1])
		for _, pid := range data[headerWords : headerWords+int(header[1])] {
			pids = append(pids, uint32(pid))
		}
		return pids, nil
	}
}

func ProcessWorkingSet(pid uint32) (uintptr, error) {
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(proc)
	// PROCESS_MEMORY_COUNTERS_EX2 gives private resident bytes, so pages
	// shared between processes aren't counted many times.
	var counters struct {
		size, pageFaults                               uint32
		peakWorkingSet, workingSet, peakPaged, paged   uintptr
		peakNonpaged, nonpaged, pagefile, peakPagefile uintptr
		privateCommit, privateWorkingSet               uintptr
		sharedCommit                                   uint64
	}
	counters.size = uint32(unsafe.Sizeof(counters))
	success, _, err := processMemory.Call(uintptr(proc), uintptr(unsafe.Pointer(&counters)), uintptr(counters.size))
	if success == 0 {
		return 0, err
	}
	return counters.privateWorkingSet, nil
}
