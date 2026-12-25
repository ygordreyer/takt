package worker

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/paths"
)

// A native job promised its memory under the held policy is stopped far
// above the promise (ExecRequest.MemLimitMB), so a first run nobody could
// size may grow. The machine's other jobs and the person at it come first
// though: once it uses more than its promise and the machine has no room
// left (sched/held.go), it is stopped there, and ends as a cap hit at what
// it used.
//
// Ending one job may free enough for the rest, and an ended job is lost
// work. So of the jobs past their promise only the one furthest past it
// ends, and the others look again. Every job's runner works that out for
// itself from the same readings; a lock and a mark in the job's runtime
// directory keep two of them from ending at the same moment.

// memGrowth is how far a job may grow past its promise; the zero value
// watches nothing.
type memGrowth struct {
	key                         string // AttemptKey
	promiseMB, keepMB, safetyMB int
	seen                        *growthSeen
}

// growthSeen is what the job's runner remembers from one look at the
// machine to the next.
type growthSeen struct {
	looked     time.Time
	shortSince time.Time       // when the system began to say memory is short; zero while it doesn't
	ahead      string          // the job that is to end before this one
	aheadSince time.Time       // and since when
	gone       string          // the job that ended last and no longer uses memory
	passed     map[string]bool // those that should have ended and didn't
	lockedOut  time.Time       // since when another runner holds the lock
}

func mayGrow(req ExecRequest) bool { return req.MemLimitMB > req.MemMB && req.MemSafetyMB > 0 }

func growthOf(req ExecRequest) memGrowth {
	if !mayGrow(req) {
		return memGrowth{}
	}
	return memGrowth{key: AttemptKey(req.JobID, req.Attempt), promiseMB: req.MemMB, keepMB: req.MemKeepMB, safetyMB: req.MemSafetyMB, seen: new(growthSeen)}
}

// machineMemory is what a machine has left, as the scheduler counts it.
type machineMemory struct {
	totalMB, freeMB int
	commitMB        int    // what Windows still commits; 0 elsewhere
	pressure        string // Machine.MemPressure
	jobs            []growingJob
	measured        bool      // jobs says what they use
	lastEnd         time.Time // when a job last ended here for want of room
}

// growingJob is a native job on the machine.
type growingJob struct {
	key              string
	promiseMB, useMB int
	mayGrow          bool // its runner ends it for want of room
	started          time.Time
	ending           time.Time // when its runner began to end it; zero while it runs
}

// readMachineMemory reads it; tests replace it. What the jobs use is read
// before what is free, so memory a job held is never missing from both.
var readMachineMemory = func() machineMemory {
	m := machineMemory{pressure: memPressureNow()}
	attempts, _ := nativeAttempts(func(req ExecRequest) bool { return req.Container == nil })
	use, ok := attemptsHeldMB(attempts)
	m.measured = ok
	for dir, req := range attempts {
		if use[dir] == 0 && !isDetachedRunnerAlive(dir, req.JobID, req.Attempt) {
			continue // killed, such as one taken back before it started: it holds no promise
		}
		m.jobs = append(m.jobs, growingJob{
			key: AttemptKey(req.JobID, req.Attempt), promiseMB: req.MemMB, useMB: use[dir], mayGrow: mayGrow(req),
			started: modTime(filepath.Join(dir, "pid")), ending: modTime(filepath.Join(dir, endingMark)),
		})
	}
	m.lastEnd = modTime(lastEndFile())
	m.commitMB = probeCommit()
	m.totalMB, m.freeMB, _ = probeMemory()
	if mb := probeUnused(); mb > 0 {
		m.freeMB = mb
	}
	return m
}

const endingMark = "out-of-room"

func lastEndFile() string { return filepath.Join(paths.DefaultCacheDir(), "out-of-room") }

func modTime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

const (
	// lookEvery is how often a job past its promise looks at the machine,
	// which lists every process there.
	lookEvery = 500 * time.Millisecond
	// shortFor is how long the system has to say that memory is short
	// before a job past its promise ends for it, and again after each that
	// did: a moment's shortage passes.
	shortFor = 10 * time.Second
	// endWithin is how long the job whose turn it is has to free its
	// memory. One that hangs doesn't keep the machine short: after that the
	// next one's turn comes.
	endWithin = 5 * time.Second
)

var growthClock = time.Now // tests replace it

// outOfRoom says whether a job using usedMB must stop for the machine's
// sake, and what the machine has free. It looks at the machine only when
// the job is past its promise.
func (g memGrowth) outOfRoom(usedMB int) (freeMB int, stop bool) {
	if g.promiseMB <= 0 || usedMB <= g.promiseMB {
		return 0, false
	}
	now := growthClock()
	if now.Sub(g.seen.looked) < lookEvery {
		return 0, false
	}
	g.seen.looked = now
	if freeMB, stop = g.look(usedMB, now); !stop {
		g.seen.lockedOut = time.Time{}
		return freeMB, false
	}
	// Its turn, by a reading another runner may have acted on meanwhile.
	unlock, ok := filelock.TryLock(lastEndFile() + ".lock")
	switch {
	case ok:
		defer unlock()
		g.seen.lockedOut = time.Time{}
		if freeMB, stop = g.look(usedMB, now); !stop {
			return freeMB, false
		}
	case g.seen.lockedOut.IsZero():
		g.seen.lockedOut = now
		return freeMB, false
	case now.Sub(g.seen.lockedOut) < endWithin:
		return freeMB, false
	}
	markEnding(g.key)
	return freeMB, true
}

// markEnding tells the other runners that the job ends now. It ends even
// where that can't be written.
var markEnding = func(key string) {
	jobs := filepath.Dir(JobRuntimeDir("job", 0))
	if err := os.WriteFile(filepath.Join(jobs, key, endingMark), nil, 0o600); err == nil {
		_ = os.WriteFile(lastEndFile(), nil, 0o600)
	}
}

// look reads the machine: is it out of room, and is it this job's turn?
func (g memGrowth) look(usedMB int, now time.Time) (freeMB int, stop bool) {
	m := readMachineMemory()
	i := slices.IndexFunc(m.jobs, func(j growingJob) bool { return j.key == g.key })
	if i < 0 {
		m.jobs, i = append(m.jobs, growingJob{key: g.key, promiseMB: g.promiseMB, mayGrow: true}), len(m.jobs)
	}
	if m.jobs[i].useMB <= 0 {
		m.jobs[i].useMB = usedMB
	}
	freeMB = m.freeMB
	if m.commitMB > 0 {
		freeMB = min(freeMB, m.commitMB)
	}
	if !g.short(m, now) {
		g.seen.ahead, g.seen.passed = "", nil
		return freeMB, false
	}
	return freeMB, g.isNext(m, m.jobs[i], now)
}

// short says whether the machine is out of room.
func (g memGrowth) short(m machineMemory, now time.Time) bool {
	switch {
	case m.pressure == "":
		g.seen.shortSince = time.Time{}
	case g.seen.shortSince.IsZero():
		g.seen.shortSince = now
	case now.Sub(g.seen.shortSince) >= shortFor && now.Sub(m.lastEnd) >= shortFor:
		return true
	}
	useMB, openMB := 0, 0
	for _, j := range m.jobs {
		useMB += j.useMB
		if j.ending.IsZero() {
			openMB += max(j.promiseMB-j.useMB, 0)
		}
	}
	// What the person's programs use counts toward what is kept for them.
	theirs := max(m.totalMB-m.freeMB-useMB, 0)
	return m.freeMB > 0 && m.freeMB-openMB < max(g.keepMB-theirs, g.safetyMB) ||
		m.commitMB > 0 && m.commitMB-openMB < g.safetyMB
}

// isNext says whether me is the job to end: the one furthest past its
// promise, and of equals the one that started last.
func (g memGrowth) isNext(m machineMemory, me growingJob, now time.Time) bool {
	for _, j := range m.jobs {
		if j.key == me.key || j.ending.IsZero() || now.Sub(j.ending) >= endWithin {
			continue
		}
		// It is freeing its memory. A process can be gone from the list a
		// moment before what it held is free, so then one more look.
		if j.useMB > 0 || !m.measured || g.seen.gone != j.key {
			if j.useMB <= 0 {
				g.seen.gone = j.key
			}
			g.seen.ahead = ""
			return false
		}
	}
	for {
		first := me
		for _, j := range m.jobs {
			if j.key != me.key && j.mayGrow && j.useMB > j.promiseMB && j.ending.IsZero() && !g.seen.passed[j.key] && endsBefore(j, first) {
				first = j
			}
		}
		switch {
		case first.key == me.key:
			return true
		case first.key != g.seen.ahead:
			g.seen.ahead, g.seen.aheadSince = first.key, now
			return false
		case now.Sub(g.seen.aheadSince) < endWithin:
			return false
		}
		if g.seen.passed == nil {
			g.seen.passed = map[string]bool{}
		}
		g.seen.passed[first.key] = true
	}
}

func endsBefore(a, b growingJob) bool {
	return cmp.Or(
		cmp.Compare(a.useMB-a.promiseMB, b.useMB-b.promiseMB),
		a.started.Compare(b.started),
		cmp.Compare(a.key, b.key)) > 0
}

func (g memGrowth) say(out io.Writer, usedMB, freeMB int) {
	if out != nil {
		fmt.Fprintf(out, "\ntakt: this job used %s of the %s it was promised, and this machine has only %s left free: Takt stopped it\n",
			formatMemCap(usedMB), formatMemCap(g.promiseMB), formatMemCap(freeMB))
	}
}

// noRoomResult is res for a job stopped for the machine's sake at usedMB.
func noRoomResult(res ExecResult, usedMB int) ExecResult {
	res.ExitCode, res.InfraError = 137, ""
	res.PeakMemMB = max(res.PeakMemMB, usedMB)
	res.FailReason = capReason(usedMB, "past its promise, and the machine had no more room")
	return res
}

type growthStop struct{ usedMB, freeMB int }

// watchGrowth samples used until done, and reports once when the job must
// stop. A nil channel (nothing to watch) never does.
func watchGrowth(g memGrowth, used func() int, done <-chan struct{}) <-chan growthStop {
	if g.promiseMB <= 0 {
		return nil
	}
	hit := make(chan growthStop, 1)
	go func() {
		t := time.NewTicker(oomPollInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				mb := used()
				if free, stop := g.outOfRoom(mb); stop {
					hit <- growthStop{mb, free}
					return
				}
			}
		}
	}()
	return hit
}
