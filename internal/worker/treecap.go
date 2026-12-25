//go:build !windows

package worker

import (
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A --here job on a Mac (or any machine without a systemd user session)
// runs as a plain process: there is no cgroup to cap it, and a build that
// outgrew its --mem took the person's machine with it, where on Linux the
// kernel stops it at its cap. So the worker caps it itself: every
// oomPollInterval it adds up the memory of the job's processes (on macOS
// their footprint, what Activity Monitor shows as Memory; elsewhere their
// resident size), and when that reaches the job's cap it stops them all.
// The job ends as a cap hit as it does on Linux ("killed: memory cap 4G
// reached (3 processes killed)"), which the coordinator retries once with
// more memory and records at the cap for sizing.

// procEntry is one process on the machine: its parent and process group.
type procEntry struct{ pid, ppid, pgid int }

// capProcs lists the machine's processes; tests replace it.
var capProcs = systemProcs

// capProcsMemKB is the memory of each of pids in KB, as well as this machine
// can tell (a process gone since is left out); tests replace it.
var capProcsMemKB = systemProcsMemKB

// psMemKB reads the resident size of pids with ps, in KB.
func psMemKB(pids []int) map[int]int64 {
	out := map[int]int64{}
	if len(pids) == 0 {
		return out
	}
	list := make([]string, len(pids))
	for i, p := range pids {
		list[i] = strconv.Itoa(p)
	}
	raw, _ := exec.Command("ps", "-o", "pid=,rss=", "-p", strings.Join(list, ",")).Output()
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		kb, err2 := strconv.ParseInt(f[1], 10, 64)
		if err1 == nil && err2 == nil {
			out[pid] = kb
		}
	}
	return out
}

// parsePSProcs reads `ps -A -o pid=,ppid=,pgid=`.
func parsePSProcs(raw string) []procEntry {
	var out []procEntry
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		pgid, e3 := strconv.Atoi(f[2])
		if e1 == nil && e2 == nil && e3 == nil {
			out = append(out, procEntry{pid, ppid, pgid})
		}
	}
	return out
}

// jobTree is the job whose first process is root: root, everything it
// started (however deep), and whatever is left in its process group (a
// daemonized child whose parent exited is reparented to init, but keeps
// the group).
func jobTree(procs []procEntry, root int) []int {
	children := map[int][]int{}
	for _, p := range procs {
		children[p.ppid] = append(children[p.ppid], p.pid)
	}
	in := map[int]bool{}
	var walk func(int)
	walk = func(pid int) {
		if in[pid] || pid <= 1 {
			return
		}
		in[pid] = true
		for _, c := range children[pid] {
			walk(c)
		}
	}
	alive := false
	for _, p := range procs {
		if p.pid == root {
			alive = true
		}
	}
	if alive {
		walk(root)
	}
	for _, p := range procs {
		if p.pgid == root {
			walk(p.pid)
		}
	}
	out := make([]int, 0, len(in))
	for _, p := range procs { // in the machine's order, for stable tests
		if in[p.pid] {
			out = append(out, p.pid)
		}
	}
	return out
}

// treeCap watches the memory of a job's processes and stops them all when
// it reaches the job's cap.
type treeCap struct {
	growth memGrowth
	root   int
	memMB  int
	out    io.Writer
	kill   func(root int, pids []int) // stops them; tests replace it
	done   chan struct{}
	wg     sync.WaitGroup

	mu         sync.Mutex
	peakMB     int
	killed     int
	outOfRoom  int  // what the job used when it was stopped for the machine's sake
	containers bool // a container client ran among its processes (containerclients.go)
}

// watchTreeCap watches the job whose first process is root, capped at
// memMB (0: no cap, only its peak is kept), until stop.
func watchTreeCap(root, memMB int, out io.Writer, growth memGrowth) *treeCap {
	t := &treeCap{growth: growth, root: root, memMB: memMB, out: out, kill: killTree, done: make(chan struct{})}
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		tick := time.NewTicker(oomPollInterval)
		defer tick.Stop()
		for {
			select {
			case <-t.done:
				return
			case <-tick.C:
				if t.sample() {
					return
				}
			}
		}
	}()
	return t
}

// sample reads the job's memory once, and stops the job when it is at its
// cap; true once it has.
func (t *treeCap) sample() bool {
	procs, err := capProcs()
	if err != nil {
		return false
	}
	pids := jobTree(procs, t.root)
	if len(pids) == 0 {
		return false
	}
	var kb int64
	for _, v := range capProcsMemKB(pids) {
		kb += v
	}
	mb := int(kb >> 10)
	t.mu.Lock()
	t.peakMB = max(t.peakMB, mb)
	seen := t.containers
	t.mu.Unlock()
	if !seen && runsContainerClient(pids) {
		t.mu.Lock()
		t.containers = true
		t.mu.Unlock()
	}
	freeMB, noRoom := 0, false
	if t.memMB <= 0 || mb < t.memMB {
		if freeMB, noRoom = t.growth.outOfRoom(mb); !noRoom {
			return false
		}
	}
	t.kill(t.root, pids)
	t.mu.Lock()
	t.killed = len(pids)
	if noRoom {
		t.outOfRoom = mb
	}
	t.mu.Unlock()
	if noRoom {
		t.growth.say(t.out, mb, freeMB)
	} else if t.out != nil {
		fmt.Fprintf(t.out, "\ntakt: this job's processes used %s, its whole %s memory cap: Takt stopped them\n", gbText(mb), formatMemCap(t.memMB))
	}
	return true
}

// stop ends the watch and returns the job's peak memory and how many of
// its processes were killed at its cap.
func (t *treeCap) stop() (peakMB, killed int) {
	if t == nil {
		return 0, 0
	}
	close(t.done)
	t.wg.Wait()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.peakMB, t.killed
}

// ranContainers says whether a container client ran among the job's
// processes while it was watched.
func (t *treeCap) ranContainers() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.containers
}

// killTree stops a job's processes: frozen first, so none starts another
// while they go (a make spawning compilers), then looked up again and
// killed, the process group as well. Those the worker may not signal (a
// --here job run as its person) are signalled as their owner.
func killTree(root int, pids []int) {
	signal := func(pids []int, sig syscall.Signal) {
		var denied []int
		for _, p := range pids {
			if err := syscall.Kill(p, sig); err == syscall.EPERM {
				denied = append(denied, p)
			}
		}
		signalAsOwners(denied, sig)
	}
	signal(pids, syscall.SIGSTOP)
	if procs, err := capProcs(); err == nil {
		seen := map[int]bool{}
		for _, p := range pids {
			seen[p] = true
		}
		for _, p := range jobTree(procs, root) {
			if !seen[p] {
				pids = append(pids, p)
			}
		}
	}
	signal(append(pids, -root), syscall.SIGKILL)
}

// plainPriorityArgv is what a plain-process job's command runs under, so it
// yields to the machine's own apps as a job in takt-jobs.slice does: nice
// 10, and in Interactive mode nice 19 and, on a Mac, background policy
// (taskpolicy -b: the efficiency cores, throttled disk and network), so the
// person at it comes first.
func plainPriorityArgv(interactive bool) []string {
	if !interactive {
		return []string{"nice", "-n", "10"}
	}
	argv := []string{"nice", "-n", "19"}
	if runtime.GOOS == "darwin" {
		if tp, err := exec.LookPath("taskpolicy"); err == nil {
			argv = append([]string{tp, "-b"}, argv...)
		}
	}
	return argv
}
