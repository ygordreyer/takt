package worker

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// Whether a job here would get any processor time at all. Neither macOS nor
// Windows says: a Mac with hundreds of runnable processes reports a third
// of its processor idle, while what runs at background priority waits for
// minutes. So the worker times the smallest process there is, at the
// priority jobs get, and one that takes too long keeps new jobs away
// (model.CPUCheck). Linux says it itself (cpupsi.go).
//
// That one is through at once also where a job would crawl: macOS favours a
// process that has used no processor time yet. So after it one that keeps
// busy for a moment says how much of a processor a job would get
// (measureShare), and little of it, twice in three times, means the machine
// is overloaded: jobs go elsewhere first (sched.Overloaded). The processor's
// use doesn't say it. In Interactive mode a Mac with Apple silicon runs jobs
// on its efficiency cores alone, which others can fill while the rest idles.
//
// What Takt's own jobs use up doesn't count: a machine they keep busy goes
// by their cores, and is free as soon as they end.
//
// There is never more than one such process. One that is stuck is left
// waiting, and the time it has waited is the reading: ending it to start
// another would only add work.

const (
	cpuCheckEvery = 10 * time.Second
	cpuCheckSlow  = 5 * time.Second // from here on jobs would starve
	cpuCheckQuick = 2 * time.Second // this many in a row under it, and they wouldn't any more:
	cpuQuickRuns  = 3

	cpuShareLow  = 40               // percent of a processor: below it a machine is overloaded
	cpuShareFine = 60               // and at this it no longer is
	cpuShareRuns = 3                // it goes by the middle one of so many
	cpuCheckOld  = 45 * time.Second // nothing measured for so long: the worker is starved too
)

type cpuWatch struct {
	mu       sync.Mutex
	measured bool // one came through
	begun    time.Time
	took     time.Duration // the last one that came through
	slow     bool
	since    time.Time
	quick    int

	spinning   bool // the process that began is the busy one
	shares     []int
	overloaded bool
	ended      time.Time

	interactive bool               // the mode jobs run in, which sets their priority
	again       context.CancelFunc // ends the check, or the pause after it
}

// begin takes in that a check starts at the priority of a mode. What was
// read at another mode's says nothing about this one.
func (w *cpuWatch) begin(now time.Time, interactive bool, again context.CancelFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if interactive != w.interactive {
		w.measured, w.slow, w.quick, w.took = false, false, 0, 0
		w.shares, w.overloaded = nil, false
	}
	w.begun, w.interactive, w.again, w.spinning = now, interactive, again, false
}

// spin takes in that the busy process starts.
func (w *cpuWatch) spin(now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.begun, w.spinning = now, true
}

// spun takes in how much of a processor it got, in percent. ours says
// Takt's own jobs are what keeps the processors busy.
func (w *cpuWatch) spun(now time.Time, share int, ours bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.begun, w.spinning, w.ended = time.Time{}, false, now
	if err != nil {
		return
	}
	if ours {
		share = 100
	}
	w.shares = append(w.shares, share)
	w.shares = w.shares[max(len(w.shares)-cpuShareRuns, 0):]
	switch mid := w.share(); {
	case mid < cpuShareLow:
		w.overloaded = true
	case mid >= cpuShareFine:
		w.overloaded = false
	}
}

// share is the middle one of the last shares, the higher of two.
func (w *cpuWatch) share() int {
	s := slices.Sorted(slices.Values(w.shares))
	return s[len(s)/2]
}

// modeIs has the check done again at once when jobs run in another mode
// than it was done in.
func (w *cpuWatch) modeIs(interactive bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.again != nil && interactive != w.interactive {
		w.again()
	}
}

// end takes in the process that began last. One that couldn't run at all
// says nothing about the processor.
func (w *cpuWatch) end(now time.Time, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	took := now.Sub(w.begun)
	w.begun, w.ended = time.Time{}, now
	if err != nil {
		return
	}
	w.measured, w.took = true, took
	w.judge(now, took)
	switch {
	case took >= cpuCheckQuick:
		w.quick = 0
	case w.slow:
		if w.quick++; w.quick >= cpuQuickRuns {
			w.slow, w.quick = false, 0
		}
	}
}

func (w *cpuWatch) judge(now time.Time, took time.Duration) {
	if took >= cpuCheckSlow && !w.slow {
		w.slow, w.since, w.quick = true, now, 0
	}
}

// reading is what the machine says of it now, or nil before there is
// anything to say. Until the first process is through, no job starts: on a
// machine that is starved from the start several would be lost by then.
func (w *cpuWatch) reading(now time.Time) *model.CPUCheck {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := &model.CPUCheck{TookMS: int(w.took.Milliseconds())}
	if len(w.shares) > 0 {
		share := w.share()
		c.SharePct, c.Overloaded = &share, w.overloaded
	}
	if !w.begun.IsZero() && w.spinning {
		// One that gets nothing at all doesn't come back to say so.
		if now.Sub(w.begun) >= cpuCheckSlow {
			none := 0
			c.SharePct, c.Overloaded = &none, true
		}
	} else if !w.begun.IsZero() {
		waited := now.Sub(w.begun)
		w.judge(now, waited)
		if !w.measured || waited >= cpuCheckSlow {
			c.TookMS, c.Waiting = int(waited.Milliseconds()), true
		}
	} else if !w.measured {
		return nil
	}
	c.Old = w.begun.IsZero() && now.Sub(w.ended) >= cpuCheckOld
	c.Slow = w.slow || !w.measured
	if w.slow {
		c.Since = w.since
	}
	return c
}

var cpuChecks struct {
	watch cpuWatch
	ours  atomic.Bool // Takt's jobs keep the processors busy, as last probed
	once  sync.Once
	stop  context.CancelFunc
	done  chan struct{}
}

// cpuCheckNow is the CPUCheck of m, probed just now. The first call starts
// the checks and gives the first one a moment to come through.
func cpuCheckNow(m model.Machine) *model.CPUCheck {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" || testing.Testing() {
		return nil
	}
	cpuChecks.once.Do(func() {
		ctx, stop := context.WithCancel(context.Background())
		cpuChecks.stop, cpuChecks.done = stop, make(chan struct{})
		first := make(chan struct{})
		go func() {
			defer close(cpuChecks.done)
			watchCPU(ctx, &cpuChecks.watch, runCPUCheck, measureShare, cpuChecks.ours.Load, func() { close(first) })
		}()
		select {
		case <-first:
		case <-time.After(time.Second):
		}
	})
	interactive, _, _ := storedInteractive()
	cpuChecks.ours.Store(jobsFillCPU(m, jobCores(interactive), unmeasuredJob(m)))
	cpuChecks.watch.modeIs(interactive)
	return madeUpLoad(m.Name, cpuChecks.watch.reading(time.Now()))
}

// jobsFillCPU says whether Takt's jobs on m use half or more of the cores
// jobs can get there. One that isn't measured may well.
func jobsFillCPU(m model.Machine, cores int, unmeasured bool) bool {
	used := 0.0
	for _, c := range m.JobsCPUCores {
		used += c
	}
	return unmeasured || used >= float64(cores)/2
}

// unmeasuredJob says whether a job runs here whose use of the processor
// nothing says, such as one in a VM of its own.
func unmeasuredJob(m model.Machine) bool {
	attempts, _ := nativeAttempts(func(req ExecRequest) bool { _, ok := m.JobsCPUCores[req.JobID]; return !ok })
	for dir, req := range attempts {
		if isDetachedRunnerAlive(dir, req.JobID, req.Attempt) {
			return true
		}
	}
	return false
}

// stopCPUCheck ends the checks, and the process of one still waiting.
func stopCPUCheck() {
	cpuChecks.once.Do(func() {}) // none starts any more
	if cpuChecks.stop != nil {
		cpuChecks.stop()
		select {
		case <-cpuChecks.done:
		case <-time.After(time.Second):
		}
	}
}

// watchCPU runs one check after the other until ctx ends. first is called
// once the first is over.
func watchCPU(ctx context.Context, w *cpuWatch, check func(context.Context, bool) error, measure func(context.Context, bool) (int, error), ours func() bool, first func()) {
	said := false
	for ctx.Err() == nil {
		interactive, _, _ := storedInteractive()
		round, again := context.WithCancel(ctx)
		w.begin(time.Now(), interactive, again)
		err := check(round, interactive)
		if round.Err() != nil {
			again()
			continue
		}
		w.end(time.Now(), err)
		if err == nil {
			before := ours()
			w.spin(time.Now())
			var share int
			share, err = measure(round, interactive)
			if round.Err() != nil {
				again()
				continue
			}
			w.spun(time.Now(), share, before || ours(), err)
		}
		if err != nil && !said {
			fmt.Fprintf(os.Stderr, "takt worker: can't time a process at the jobs' priority: %v\n", err)
			said = true
		}
		if first != nil {
			first()
			first = nil
		}
		select {
		case <-round.Done():
		case <-time.After(cpuCheckEvery):
		}
		again()
	}
}

// cpuNotes says on the machine's own card and in takt doctor why it gets
// no jobs, or only those that find no room elsewhere.
func cpuNotes(m model.Machine) []model.ReadyItem {
	if why := m.CPUStarved(); why != "" {
		return []model.ReadyItem{{What: "Processor", Detail: "no new jobs start here, since they would be " + why}}
	}
	if why, _ := m.CPUOverloaded(); why != "" {
		return []model.ReadyItem{{What: "Processor", Detail: "slowed by other work: " + why + "; jobs go elsewhere first"}}
	}
	return nil
}
