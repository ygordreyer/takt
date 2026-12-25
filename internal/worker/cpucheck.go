package worker

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sync"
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
// There is never more than one such process. One that is stuck is left
// waiting, and the time it has waited is the reading: ending it to start
// another would only add work.

const (
	cpuCheckEvery = 10 * time.Second
	cpuCheckSlow  = 5 * time.Second // from here on jobs would starve
	cpuCheckQuick = 2 * time.Second // this many in a row under it, and they wouldn't any more:
	cpuQuickRuns  = 3
)

type cpuWatch struct {
	mu       sync.Mutex
	measured bool // one came through
	begun    time.Time
	took     time.Duration // the last one that came through
	slow     bool
	since    time.Time
	quick    int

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
	}
	w.begun, w.interactive, w.again = now, interactive, again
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
	w.begun = time.Time{}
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
	if !w.begun.IsZero() {
		waited := now.Sub(w.begun)
		w.judge(now, waited)
		if !w.measured || waited >= cpuCheckSlow {
			c.TookMS, c.Waiting = int(waited.Milliseconds()), true
		}
	} else if !w.measured {
		return nil
	}
	c.Slow = w.slow || !w.measured
	if w.slow {
		c.Since = w.since
	}
	return c
}

var cpuChecks struct {
	watch cpuWatch
	once  sync.Once
	stop  context.CancelFunc
	done  chan struct{}
}

// cpuCheckNow is Machine.CPUCheck. The first call starts the checks and
// gives the first one a moment to come through.
func cpuCheckNow() *model.CPUCheck {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" || testing.Testing() {
		return nil
	}
	cpuChecks.once.Do(func() {
		ctx, stop := context.WithCancel(context.Background())
		cpuChecks.stop, cpuChecks.done = stop, make(chan struct{})
		first := make(chan struct{})
		go func() {
			defer close(cpuChecks.done)
			watchCPU(ctx, &cpuChecks.watch, runCPUCheck, func() { close(first) })
		}()
		select {
		case <-first:
		case <-time.After(time.Second):
		}
	})
	interactive, _, _ := storedInteractive()
	cpuChecks.watch.modeIs(interactive)
	return cpuChecks.watch.reading(time.Now())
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
func watchCPU(ctx context.Context, w *cpuWatch, check func(context.Context, bool) error, first func()) {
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
// no jobs.
func cpuNotes(m model.Machine) []model.ReadyItem {
	why := m.CPUStarved()
	if why == "" {
		return nil
	}
	return []model.ReadyItem{{What: "Processor", Detail: "no new jobs start here, since they would be " + why}}
}
