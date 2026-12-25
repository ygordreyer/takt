//go:build !windows

package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Nothing a job started outlives it, however it ends: a process it left in
// the background, one started with nohup, one that made a session of its
// own. (Windows does this with the job's Job Object, winnative_windows.go.)
//
// A process is the job's when one of these proves it, and it started no
// earlier than the job did:
//
//   - its environment holds the job's mark, a random value no other job has;
//   - it descends from a process known to be the job's. macOS numbers every
//     process once per boot and keeps its parent's number after the parent
//     ended; on Linux the runner adopts the job's orphans;
//   - it is in a process group or cgroup of the job's.
//
// Its name and arguments are never looked at. A process is known by its pid
// and its start time together, checked again right before it is signalled,
// so a pid the system gave to someone else since is left alone.
//
// macOS hides the environment of its own programs (/bin/sleep), so there
// the runner follows the job's forks as they happen (leftovers_darwin.go).

// jobMarkEnv names the variable that marks a job's processes.
const jobMarkEnv = "TAKT_JOB_MARK"

// leftFile is the runner's record of a job's processes, in the attempt's
// directory. It is there while something of the job may run.
const leftFile = "processes"

// leftGrace is how long a job's last processes may take to end by
// themselves once its command ended: a tee still writes what it read.
const leftGrace = 2 * time.Second

// leftStuck is how long after KILL a process is waited for: one in an
// uninterruptible call, or one this user may not signal.
const leftStuck = 20 * time.Second

// procID is a process, not only its number.
type procID struct {
	pid   int
	start int64  // in the system's own unit
	uniq  uint64 // macOS: never given to another process until a restart
}

type liveProc struct {
	procID
	ppid, pgid, uid int
	parent          uint64 // uniq of the process that started it
	ended           bool   // a zombie: over, not yet collected
}

// leftovers is what is known of a job's processes.
type leftovers struct {
	mu     sync.Mutex
	dir    string // "" keeps no record
	mark   string
	root   procID // its first process, whose group has its number
	sid    int    // the session the root started in
	runner procID
	group  int             // the runner's process group, none of the job's
	known  map[int]procID  // seen, and not seen to be over
	uniqs  map[uint64]bool // macOS: every process seen, over or not
	cgroup func() []int    // Linux: its scope's processes
	record *os.File
	size   int
}

// leaveNothing marks the job req is about to start.
func leaveNothing(req *ExecRequest) *leftovers {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	j := &leftovers{mark: hex.EncodeToString(raw), known: map[int]procID{}, uniqs: map[uint64]bool{}}
	req.Env = append(req.Env[:len(req.Env):len(req.Env)], jobMarkEnv+"="+j.mark)
	if req.JobID != "" {
		if dir := JobRuntimeDir(req.JobID, req.Attempt); isDirPath(dir) {
			j.dir = dir
		}
	}
	adoptOrphans()
	return j
}

// watch follows the job from cmd, just started and not yet waited for. The
// returned function waits until nothing of the job is left, and says on out
// what had to be ended. It changes nothing of the job's result.
func (j *leftovers) watch(ctx context.Context, cmd *exec.Cmd, cgroup string, out io.Writer) (wait func()) {
	pid := cmd.Process.Pid
	root, ok := readProc(pid)
	if !ok {
		return func() {} // no process table to go by
	}
	j.root, j.group = root.procID, syscall.Getpgrp()
	j.sid, _ = sessionOf(os.Getpid())
	if self, ok := readProc(os.Getpid()); ok {
		j.runner = self.procID
	}
	if cgroup != "" {
		j.cgroup = func() []int { return cgroupPIDs(cgroup) }
	}
	j.startRecord()
	j.add(root)
	unfollow := j.follow()
	var ended, stuck int
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitExited(pid)
		unfollow()
		if ctx.Err() != nil {
			ended, stuck = j.end(0, true)
		} else {
			ended, stuck = j.end(leftGrace, false)
		}
	}()
	return func() {
		<-done
		if out != nil {
			if words := leftWords(ended, stuck); words != "" {
				fmt.Fprintln(out, "takt: "+words)
			}
		}
		j.closeRecord(stuck == 0)
	}
}

func leftWords(ended, stuck int) string {
	plural := func(n int) string {
		if n == 1 {
			return "1 process"
		}
		return fmt.Sprintf("%d processes", n)
	}
	switch {
	case stuck > 0:
		return fmt.Sprintf("ended %s this job left running; %d of them can't be ended and may still run", plural(ended), stuck)
	case ended > 0:
		return fmt.Sprintf("ended %s this job left running", plural(ended))
	}
	return ""
}

// add notes p as the job's. j.mu is held, or j not yet shared.
func (j *leftovers) add(p liveProc) {
	if k, ok := j.known[p.pid]; ok && k == p.procID {
		return
	}
	j.known[p.pid] = p.procID
	if p.uniq != 0 {
		j.uniqs[p.uniq] = true
	}
	if j.record != nil {
		n, _ := fmt.Fprintf(j.record, "p %d %d %d\n", p.pid, p.start, p.uniq)
		j.size += n
	}
}

// look returns the job's processes that run now. byMark also searches the
// environments of processes nothing else ties to the job, which costs a
// call for each process started since the job was. ok is false when the
// process table can't be read.
func (j *leftovers) look(byMark bool) (procs []liveProc, ok bool) {
	table := readProcs()
	if _, sane := table[os.Getpid()]; !sane {
		return nil, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	in, groups := map[int]bool{}, map[int]bool{}
	take := func(p liveProc) {
		in[p.pid] = true
		if p.pgid > 1 && p.pgid != j.group && p.pgid != syscall.Getpgrp() {
			groups[p.pgid] = true
		}
		j.add(p)
	}
	for pid, k := range j.known {
		if p, alive := table[pid]; alive && p.procID == k {
			take(p)
		} else {
			delete(j.known, pid)
		}
	}
	if j.cgroup != nil {
		for _, pid := range j.cgroup() {
			if p, alive := table[pid]; alive && p.start >= j.root.start {
				take(p)
			}
		}
	}
	runnerRuns := table[j.runner.pid].procID == j.runner
	mine := func(p liveProc) bool {
		if in[p.ppid] || groups[p.pgid] || p.uniq != 0 && (j.uniqs[p.uniq] || j.uniqs[p.parent]) {
			return true
		}
		if p.pgid == j.root.pid { // the root's own group, the root gone
			if sid, ok := sessionOf(p.pid); ok && sid == j.sid {
				return true
			}
		}
		return adopts && runnerRuns && p.ppid == j.runner.pid && p.pgid != j.group && !markedOther(p.pid, j.mark)
	}
	may := func(p liveProc) bool {
		return !in[p.pid] && p.pid > 1 && p.pid != os.Getpid() && p.pid != j.runner.pid && p.start >= j.root.start
	}
	grow := func() {
		for grew := true; grew; {
			grew = false
			for _, p := range table {
				if may(p) && mine(p) {
					take(p)
					grew = true
				}
			}
		}
	}
	grow()
	if byMark {
		found := false
		for _, p := range table {
			if may(p) && !p.ended && hasMark(p.pid, j.mark) {
				take(p)
				found = true
			}
		}
		if found {
			grow()
		}
	}
	for pid := range in {
		p := table[pid]
		if p.ended {
			if adopts && p.ppid == os.Getpid() && p.pid != j.root.pid {
				collect(p.pid) // adopted, and nobody else waits for it
			}
			continue
		}
		procs = append(procs, p)
	}
	return procs, true
}

// end returns once none of the job's processes is left: those there after
// grace get TERM, and KILL StopGrace later, like a job that is stopped.
// stopping says the job's own process group was sent TERM already, which
// needs no count. stuck processes survived that.
func (j *leftovers) end(grace time.Duration, stopping bool) (ended, stuck int) {
	from := time.Now()
	term := map[procID]time.Time{}
	pause := 20 * time.Millisecond
	for byMark := true; ; time.Sleep(pause) {
		procs, ok := j.look(byMark)
		if !ok {
			return ended, 0
		}
		if len(procs) == 0 {
			if byMark {
				return ended, 0
			}
			byMark = true // the last word is a full look
			continue
		}
		byMark = false
		pause = min(pause*2, 200*time.Millisecond)
		if time.Since(from) < grace {
			continue
		}
		stuck = 0
		for _, p := range procs {
			at, told := term[p.procID]
			switch {
			case !told:
				term[p.procID] = time.Now()
				if stopping && p.pgid == j.root.pid {
					continue
				}
				ended++
				signalProc(p.procID, syscall.SIGTERM)
			case time.Since(at) > StopGrace+leftStuck:
				stuck++
			case time.Since(at) > StopGrace:
				signalProc(p.procID, syscall.SIGKILL)
			}
		}
		if stuck == len(procs) {
			return ended, stuck
		}
	}
}

// signalProc signals p if its number is still its own.
func signalProc(p procID, sig syscall.Signal) {
	if now, ok := readProc(p.pid); !ok || now.procID != p {
		return
	}
	if errors.Is(syscall.Kill(p.pid, sig), syscall.EPERM) {
		signalAsOwners([]int{p.pid}, sig) // a --here job that runs as a person
	}
}

// startRecord begins the record a stop goes by when the runner is gone.
func (j *leftovers) startRecord() {
	if j.dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(j.dir, leftFile), os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	j.size, _ = j.writeRecord(f)
	j.record = f
}

// rewriteRecord leaves out what is over. j.mu is held.
func (j *leftovers) rewriteRecord() {
	if j.record == nil {
		return
	}
	path := filepath.Join(j.dir, leftFile)
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	size, err := j.writeRecord(f)
	if err == nil {
		err = os.Rename(path+".new", path)
	}
	if err != nil {
		_ = f.Close()
		return
	}
	_ = j.record.Close()
	j.record, j.size = f, size
}

func (j *leftovers) writeRecord(w io.Writer) (int, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "boot %s\nmark %s\nroot %d %d %d\nrunner %d %d %d\ngroup %d %d\n", bootID(), j.mark,
		j.root.pid, j.root.start, j.root.uniq, j.runner.pid, j.runner.start, j.runner.uniq, j.group, j.sid)
	for _, k := range j.known {
		fmt.Fprintf(&b, "p %d %d %d\n", k.pid, k.start, k.uniq)
	}
	return io.WriteString(w, b.String())
}

func (j *leftovers) closeRecord(gone bool) {
	if j.record == nil {
		return
	}
	_ = j.record.Close()
	j.record = nil
	if gone {
		_ = os.Remove(filepath.Join(j.dir, leftFile))
	}
}

// openLeft reads the record in an attempt's directory; nil when nothing of
// the attempt can be left.
func openLeft(dir string) *leftovers {
	raw, err := os.ReadFile(filepath.Join(dir, leftFile))
	if err != nil {
		return nil
	}
	j := &leftovers{dir: dir, known: map[int]procID{}, uniqs: map[uint64]bool{}}
	boot := ""
	for line := range strings.Lines(string(raw)) {
		kind, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		var p procID
		switch kind {
		case "boot":
			boot = rest
		case "mark":
			j.mark = rest
		case "group":
			_, _ = fmt.Sscan(rest, &j.group, &j.sid)
		case "root", "runner", "p":
			if n, _ := fmt.Sscan(rest, &p.pid, &p.start, &p.uniq); n != 3 {
				continue // cut off as its runner was killed
			}
			switch kind {
			case "root":
				j.root = p
			case "runner":
				j.runner = p
			default:
				j.known[p.pid] = p
				if p.uniq != 0 {
					j.uniqs[p.uniq] = true
				}
			}
		}
	}
	if boot != bootID() || j.mark == "" || j.root.pid == 0 {
		return nil // the machine restarted since, or nothing had started
	}
	return j
}

// stopLeft is called as an attempt is stopped, before its runner is: it
// notes what the job runs while that can still be told, and stops what a
// stop of the runner's process tree doesn't reach. The returned function
// waits until all of it is gone.
func stopLeft(dir string) (wait func()) {
	j := openLeft(dir)
	if j == nil {
		return func() {}
	}
	procs, ok := j.look(true)
	if !ok {
		return func() {}
	}
	tree := map[int]bool{}
	for _, p := range runtimeDirTargets(dir).pids {
		tree[p] = true
	}
	early := 0
	for _, p := range procs {
		if !tree[p.pid] {
			early++
			signalProc(p.procID, syscall.SIGTERM)
		}
	}
	return func() {
		ended, stuck := j.end(0, true)
		ended = max(ended, early)
		if stuck == 0 {
			_ = os.Remove(filepath.Join(dir, leftFile))
		}
		if words := leftWords(ended, stuck); words != "" {
			_ = os.WriteFile(filepath.Join(dir, leftWordsFile), []byte(words), 0o600)
		}
	}
}

// leftNow says how many of an attempt's processes still run.
func leftNow(dir string) int {
	j := openLeft(dir)
	if j == nil {
		return 0
	}
	procs, _ := j.look(true)
	return len(procs)
}
