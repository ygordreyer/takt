package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func TestCPUWatch(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	var w cpuWatch
	slow := func(want bool, when string) {
		t.Helper()
		c := w.reading(now)
		if c == nil || c.Slow != want {
			t.Fatalf("%s: %+v, want slow %v", when, c, want)
		}
	}
	run := func(took time.Duration) {
		w.begin(now, false, nil)
		now = now.Add(took)
		w.end(now, nil)
	}
	if w.reading(now) != nil {
		t.Fatal("a reading before there was a check")
	}
	w.begin(now, false, nil)
	slow(true, "until the first is through")
	now = now.Add(20 * time.Millisecond)
	w.end(now, nil)
	slow(false, "after a quick one")
	run(3 * time.Second)
	slow(false, "neither quick nor slow")

	w.begin(now, false, nil)
	now = now.Add(4 * time.Second)
	slow(false, "waiting for 4 seconds")
	now = now.Add(time.Second)
	slow(true, "waiting for 5 seconds")
	since := now
	now = now.Add(time.Minute)
	c := w.reading(now)
	if !c.Waiting || c.TookMS != 65000 || !c.Since.Equal(since) {
		t.Fatalf("a stuck one reads %+v", c)
	}
	w.end(now, nil)
	slow(true, "once the stuck one came through")
	run(time.Second)
	run(time.Second)
	run(3 * time.Second) // not quick: they count from the start again
	run(time.Second)
	run(time.Second)
	slow(true, "after two quick ones in a row")
	run(time.Second)
	slow(false, "after three")

	stopped := false
	w.begin(now, false, func() { stopped = true })
	if w.modeIs(false); stopped {
		t.Fatal("stopped in the mode it runs in")
	}
	if w.modeIs(true); !stopped {
		t.Fatal("goes on at the priority of the mode before")
	}
	w.begin(now, true, nil)
	slow(true, "until the first at the new priority is through")
	run(10 * time.Second) // back in the first mode
	run(20 * time.Millisecond)
	slow(true, "one quick one after a slow one")
	w.begin(now, true, nil)
	now = now.Add(20 * time.Millisecond)
	w.end(now, nil)
	slow(false, "a slow one in another mode doesn't count")
}

func TestCPUCheckThatCantRunSaysNothing(t *testing.T) {
	var w cpuWatch
	w.begin(time.Now(), false, nil)
	w.end(time.Now(), errors.New("no such file"))
	if c := w.reading(time.Now()); c != nil {
		t.Fatalf("reads %+v", c)
	}
}

// A stuck check stays the only one, and goes when the checks end.
func TestOneCPUCheckAtATime(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	started, over := make(chan struct{}, 10), make(chan struct{})
	go func() {
		defer close(over)
		watchCPU(ctx, &cpuWatch{}, func(ctx context.Context, _ bool) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}, nil, nil, nil)
	}()
	<-started
	time.Sleep(50 * time.Millisecond)
	if len(started) > 0 {
		t.Error("another one started beside it")
	}
	stop()
	select {
	case <-over:
	case <-time.After(5 * time.Second):
		t.Fatal("it outlived the checks")
	}
}

func TestStarvedMachineSaysSo(t *testing.T) {
	if n := cpuNotes(model.Machine{CPUCheck: &model.CPUCheck{TookMS: 20}}); n != nil {
		t.Errorf("a quick one says %+v", n)
	}
	share := 18
	for want, c := range map[string]model.CPUCheck{
		"no new jobs start here, since they would be starved: a tiny process at its jobs' priority has waited 1m29s for processor time": {TookMS: 88978, Slow: true, Waiting: true},
		"slowed by other work: a tiny process took 6s to run; jobs go elsewhere first":                                                  {TookMS: 6000, Slow: true},
		"slowed by other work: a job would get about 18% of a processor; jobs go elsewhere first":                                       {TookMS: 20, SharePct: &share, Overloaded: true},
		"slowed by other work: its worker gets too little processor time to say how much; jobs go elsewhere first":                      {TookMS: 20, Old: true},
	} {
		if n := cpuNotes(model.Machine{CPUCheck: &c}); len(n) != 1 || n[0].Blocking || n[0].Detail != want {
			t.Errorf("says %+v, want %s", n, want)
		}
	}
}

func TestRunCPUCheck(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := runCPUCheck(ctx, false); err != nil {
		t.Fatal(err)
	}
}
