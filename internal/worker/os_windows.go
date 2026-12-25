//go:build windows

package worker

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

var procGetSystemTimes = kernel32.NewProc("GetSystemTimes")

// probeCPU measures CPU use over a quarter second: the share of idle time
// GetSystemTimes counts, taken away.
func probeCPU() float64 {
	read := func() (idle, total uint64, ok bool) {
		var i, k, u windows.Filetime
		r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
		ft := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
		return ft(i), ft(k) + ft(u), r != 0 // kernel time includes idle time
	}
	i1, t1, ok1 := read()
	time.Sleep(250 * time.Millisecond)
	i2, t2, ok2 := read()
	if !ok1 || !ok2 || t2 <= t1 {
		return 0
	}
	busy := 100 * (1 - float64(i2-i1)/float64(t2-t1))
	return max(0, min(100, busy))
}

func probeMemory() (totalMB, availMB int, psi float64) {
	var st memoryStatusEx
	st.Length = uint32(unsafe.Sizeof(st))
	r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st)))
	if r != 0 {
		totalMB = int(st.TotalPhys / (1024 * 1024))
		availMB = int(st.AvailPhys / (1024 * 1024))
	}
	return totalMB, availMB, 0
}

// probeCommit is what Windows can still commit, in MB: AvailPageFile is what
// is left of the commit limit (memory and page file), despite its name.
func probeCommit() int {
	var st memoryStatusEx
	st.Length = uint32(unsafe.Sizeof(st))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st))); r == 0 {
		return 0
	}
	return int(st.AvailPageFile >> 20)
}

func probeFeatures() []string {
	feats := []string{runtime.GOOS, runtime.GOARCH}
	if gitship.FindGit() {
		feats = append(feats, "git") // jobs are checked out with it (nativeWindowsRefusal)
	}
	if windowsVMReady() {
		// and Windows jobs in fresh VMs here, from a project's own image when
		// its takt.yml declares one (this build's way of building it)
		feats = append(feats, "windows-vm", model.WindowsSetupFeature)
	}
	return feats
}

// Exec runs a job in place (--here), in its working directory as it is,
// as cmd.exe runs it, in a Job Object capped at its memory, as a Windows
// job runs in its checkout (winnative_windows.go).
func Exec(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if out == nil {
		out = io.Discard
	}
	if msg := HereRefused(req.WorkDir); msg != "" {
		fmt.Fprintln(out, "takt worker:", msg)
		return ExecResult{ExitCode: 1, InfraError: msg}
	}
	if dir, ok := WindowsServiceHere(); ok && strings.EqualFold(filepath.Clean(req.WorkDir), filepath.Clean(dir)) {
		_ = os.MkdirAll(dir, 0o755) // the folder of Takt's own a first try runs in
	}
	if req.WorkDir != "" {
		if st, err := os.Stat(req.WorkDir); err != nil || !st.IsDir() {
			msg := fmt.Sprintf("working directory does not exist: %s", req.WorkDir)
			fmt.Fprintln(out, "takt worker:", msg)
			return ExecResult{ExitCode: 2, InfraError: msg}
		}
	}
	if req.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer cancel()
	}
	var err error
	if req.wrapper, err = jobWrapper(); err != nil {
		fmt.Fprintln(out, "takt worker:", err)
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	if err := req.launch(); err != nil {
		return refusedLaunch(err)
	}
	// Takt sends no prepare command for --here.
	res := runCapped(ctx, req.wrapper, jobObjectName(req.JobID, req.Attempt), winCommandLine(req.Command), req.WorkDir, req.Env, memBoundsOf(req), req.Interactive, out)
	if ctx.Err() == context.DeadlineExceeded {
		res.ExitCode, res.InfraError = 124, "timeout"
	}
	return res
}

func hasSystemdUser() bool { return false }

// machineMemPressure: Windows has no PSI to split.
func machineMemPressure(host float64) (outside, jobs float64, sessions []model.SessionPressure, byJob map[string]float64) {
	return host, 0, nil, nil
}

// gpuMemByJob: Windows has no cgroups to tell a job's processes by.
func gpuMemByJob([]gpuApp, string) map[string]int { return nil }

// jobsMemoryHere: Windows has no cgroups to measure the jobs in.
func jobsMemoryHere() (map[string]int, int, int, bool) { return nil, 0, 0, false }

// vmJobsMemory: Windows runs no container jobs in a Docker VM of its own.
func vmJobsMemory() (map[string]int, map[string]float64, bool) { return nil, nil, false }

// jobsCPUHere: Windows has no cgroups to read the jobs' CPU from.
func jobsCPUHere() map[string]float64 { return nil }
