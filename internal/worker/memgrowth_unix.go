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

// probeUnused is Machine.MemUnusedMB of a Mac with totalMB, 0 elsewhere.
func probeUnused(totalMB int) int {
	if runtime.GOOS != "darwin" {
		return 0
	}
	out, err := output("vm_stat")
	if err != nil {
		return 0
	}
	return unusedMB(string(out), totalMB)
}

var vmStatPageSize = regexp.MustCompile(`page size of (\d+) bytes`)

// unusedMB is totalMB less what programs hold and can't drop, the system,
// and what the compressor holds, from vm_stat: what Activity Monitor
// leaves out of Memory Used. 0 when vm_stat doesn't say.
func unusedMB(vmStat string, totalMB int) int {
	size := vmStatPageSize.FindStringSubmatch(vmStat)
	if size == nil || totalMB <= 0 {
		return 0
	}
	page, _ := strconv.ParseInt(size[1], 10, 64)
	pages, found := int64(0), 0
	for _, line := range strings.Split(vmStat, "\n") {
		name, count, _ := strings.Cut(line, ":")
		n, err := strconv.ParseInt(strings.TrimRight(strings.TrimSpace(count), "."), 10, 64)
		if err != nil {
			continue
		}
		switch name {
		case "Anonymous pages", "Pages wired down", "Pages occupied by compressor":
			pages += n
			found++
		case "Pages purgeable":
			pages -= n
		}
	}
	if found < 3 {
		return 0
	}
	return max(totalMB-int(pages*page>>20), 1)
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
