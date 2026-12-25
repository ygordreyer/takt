//go:build !windows

package worker

import (
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// probeCommit is 0 where no commit limit stands apart from memory.
func probeCommit() int { return 0 }

// probeUnused is Machine.MemUnusedMB of a Mac, 0 elsewhere.
func probeUnused() int {
	if runtime.GOOS != "darwin" {
		return 0
	}
	out, err := output("vm_stat")
	if err != nil {
		return 0
	}
	return unusedMB(string(out))
}

// attemptsHeldMB is what the job of each runtime directory uses, measured as
// its own runner does (treeCap): with what macOS compressed, which leaves a
// job's resident size just when memory is short. Not known elsewhere, where
// no job may grow.
func attemptsHeldMB(attempts map[string]ExecRequest) (map[string]int, bool) {
	if runtime.GOOS != "darwin" {
		return nil, false
	}
	procs, err := capProcs()
	if err != nil {
		return nil, false
	}
	held := map[string]int{}
	for dir := range attempts {
		runner := readPIDFile(dir)
		if runner <= 1 {
			continue
		}
		var kb int64
		for _, p := range procs {
			if p.ppid == runner {
				for _, v := range capProcsMemKB(jobTree(procs, p.pid)) {
					kb += v
				}
			}
		}
		held[dir] = int(kb >> 10)
	}
	return held, true
}

// memPressureNow is Machine.MemPressure: what macOS says, "" elsewhere.
func memPressureNow() string {
	level, _, ok := sysctlMemPressure()
	if !ok || level <= 1 {
		return ""
	}
	name, _ := darwinPressure(level, 0)
	return name
}

var vmStatPageSize = regexp.MustCompile(`page size of (\d+) bytes`)

// unusedMB is the free, purgeable and file-backed pages of vm_stat, which
// macOS gives a program without compressing or swapping anything. Its
// file-backed pages count the speculative ones already. 0 when vm_stat
// doesn't say.
func unusedMB(vmStat string) int {
	size := vmStatPageSize.FindStringSubmatch(vmStat)
	if size == nil {
		return 0
	}
	page, _ := strconv.ParseInt(size[1], 10, 64)
	pages, found := int64(0), 0
	for _, line := range strings.Split(vmStat, "\n") {
		name, count, _ := strings.Cut(line, ":")
		switch name {
		case "Pages free", "Pages purgeable", "File-backed pages":
			if n, err := strconv.ParseInt(strings.TrimRight(strings.TrimSpace(count), "."), 10, 64); err == nil {
				pages += n
				found++
			}
		}
	}
	if found < 3 {
		return 0
	}
	return max(int(pages*page>>20), 1)
}

// stoppedFor is what the job used when it was stopped for the machine's
// sake, or 0. It is read after stop.
func (t *treeCap) stoppedFor() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.outOfRoom
}

// maxRSSMB is the most memory a finished process, or one it waited for,
// held: at least 1 when the system says anything.
func maxRSSMB(ps *os.ProcessState) int {
	if ps == nil {
		return 0
	}
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru.Maxrss <= 0 {
		return 0
	}
	kb := int64(ru.Maxrss)
	if runtime.GOOS == "darwin" {
		kb /= 1024 // macOS counts bytes
	}
	return int(max(kb/1024, 1))
}
