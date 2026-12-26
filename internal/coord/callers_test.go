package coord

import (
	"context"
	"io"
	"net/http/httptrace"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A waiting client on another computer asks again and again, and hears the
// end of a job that takes longer than one question.
func TestARemoteWaitOutlastsItsRounds(t *testing.T) {
	c, cfg := remoteFleet(t)
	cl := NewRemoteClient(cfg)
	j, err := cl.Submit(t.Context(), model.Job{Command: "true", Needs: model.Needs{Features: []string{"nowhere"}}})
	if err != nil {
		t.Fatal(err)
	}
	cur, again, err := cl.waitOnce(t.Context(), j.ID)
	if err != nil || !again || cur.ID != j.ID || cur.State != model.StateQueued {
		t.Fatalf("one round: %s %s again %v, %v", cur.ID, cur.State, again, err)
	}
	time.AfterFunc(time.Second, func() { _ = c.Cancel(j.ID, "enough") })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if got, err := cl.Wait(ctx, j.ID); err != nil || got.State != model.StateCancelled || got.Reason != "enough" {
		t.Fatalf("waited: %s (%s), %v", got.State, got.Reason, err)
	}
}

// The lease counts only the time nobody waits, and only for jobs that
// someone should wait for.
func TestSilentCallers(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiters = map[string][]chan model.Job{"waited": {nil}}
	jobs := []model.Job{{ID: "gone"}, {ID: "waited"}, {ID: "local", SubmitterPID: 1}, {ID: "detached", Detached: true}, {ID: "new"}}
	if s := c.silentCallersLocked(jobs[:4]); len(s) != 0 {
		t.Errorf("silent at first sight: %v", s)
	}
	if len(c.alone) != 1 {
		t.Errorf("counts for %v", c.alone)
	}
	ago := time.Now().Add(-CallerLease)
	c.alone["gone"] = aloneJob{since: ago, there: ago}
	if s := c.silentCallersLocked(jobs); len(s) != 1 || s["gone"] != ReasonCallerGone {
		t.Errorf("silent: %v", s)
	}
	c.waiters["gone"] = c.waiters["waited"]
	c.silentCallersLocked(jobs)
	delete(c.waiters, "gone")
	if s := c.silentCallersLocked(jobs); len(s) != 0 {
		t.Errorf("a caller that came back didn't get the whole lease again: %v", s)
	}
}

// How long a caller may be silent depends on whether its computer is there.
func TestSilentCallersOnAComputerThatIsAway(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	linkWorker(t, c, "desk", false)
	here, away := model.Job{ID: "here", Submitter: "desk"}, model.Job{ID: "away", Submitter: "asleep"}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for _, tc := range []struct {
		name         string
		job          model.Job
		since, there time.Duration // ago, there 0 for away
		linked       time.Duration // ago
		want         string
	}{
		{"just silent", here, CallerLease - 5*time.Second, CallerLease - 5*time.Second, time.Hour, ""},
		{"killed", here, CallerLease, CallerLease, time.Hour, ReasonCallerGone},
		{"away", away, 29 * time.Minute, 0, 0, ""},
		{"away since it was seen there", away, 29 * time.Minute, 29 * time.Minute, 0, ""},
		{"away for too long", away, 30 * time.Minute, 0, 0, ReasonCallerAway},
		{"back", here, 45 * time.Minute, 0, 0, ""},
		{"back alone", here, 45 * time.Minute, CallerLease, CallerLease, ReasonCallerGone},
		{"back before anyone saw it gone", here, 2 * time.Minute, 2 * time.Minute, 10 * time.Second, ""},
	} {
		a := aloneJob{since: now.Add(-tc.since)}
		if tc.there > 0 {
			a.there = now.Add(-tc.there)
		}
		c.alone = map[string]aloneJob{tc.job.ID: a}
		c.connectedAt = map[string]time.Time{here.Submitter: now.Add(-tc.linked)}
		if got := c.silentCallersLocked([]model.Job{tc.job})[tc.job.ID]; got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	c.connectedAt = map[string]time.Time{}
	if err := c.store.SetFleetSetting(callerLeaseKey, "2h"); err != nil {
		t.Fatal(err)
	}
	c.alone = map[string]aloneJob{away.ID: {since: now.Add(-time.Hour)}}
	if s := c.silentCallersLocked([]model.Job{away}); len(s) != 0 {
		t.Errorf("the fleet's caller-lease doesn't count: %v", s)
	}
}

func TestParseCallerLease(t *testing.T) {
	for s, want := range map[string]time.Duration{"": 30 * time.Minute, "2h": 2 * time.Hour, "60s": time.Minute, "59s": 0, "off": 0, "10": 0} {
		if d, err := ParseCallerLease(s); d != want || (err != nil) != (want == 0) {
			t.Errorf("%q: %s, %v", s, d, err)
		}
	}
}

// A question asked before the computer slept ends right after it, by the
// clock on the wall; a sleep is a parent that never ends here.
func TestAWallTimeout(t *testing.T) {
	old := wallTick
	wallTick = 10 * time.Millisecond
	defer func() { wallTick = old }()
	ctx, cancel := withWallTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	time.Sleep(20 * time.Millisecond)
	if ctx.Err() != nil {
		t.Error("ended early")
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Error("never ended")
	}
}

// A submit whose first answer got lost in a sleep longer than the whole
// retry time is still asked about once more.
func TestASubmitAcrossASleep(t *testing.T) {
	old := SubmitRetryFor
	SubmitRetryFor = 50 * time.Millisecond
	defer func() { SubmitRetryFor = old }()
	sends := 0
	err := submitOnce(t.Context(), "j", func(ctx context.Context) error {
		httptrace.ContextClientTrace(ctx).GotConn(httptrace.GotConnInfo{})
		if sends++; sends > 1 {
			return nil
		}
		time.Sleep(2 * SubmitRetryFor)
		return &UnreachableError{msg: "connection lost"}
	})
	if err != nil || sends != 2 {
		t.Errorf("%v after %d sends", err, sends)
	}
}

// The result of a job that is over is asked for again while the coordinator
// doesn't answer, and never after an answer.
func TestAskAgain(t *testing.T) {
	old := AskAgainFor
	defer func() { AskAgainFor = old }()
	lost, refused := &UnreachableError{msg: "no route"}, &RefusedError{Status: 404}
	for _, tc := range []struct {
		name  string
		limit time.Duration
		errs  []error
		asked int
		want  error
	}{
		{"answers", time.Minute, []error{nil}, 1, nil},
		{"comes back", time.Minute, []error{lost, io.ErrUnexpectedEOF, nil}, 3, nil},
		{"refuses", time.Minute, []error{lost, refused, nil}, 2, refused},
		{"stays away", 0, []error{lost, lost, nil}, 2, lost},
	} {
		AskAgainFor = tc.limit
		asked, said := 0, 0
		err := AskAgain(t.Context(), func() error { asked++; return tc.errs[asked-1] }, func(error) { said++ })
		if err != tc.want || asked != tc.asked || said != min(1, tc.asked-1) {
			t.Errorf("%s: %v after %d questions, said %d times", tc.name, err, asked, said)
		}
	}
}

// A job others share the run of outlives its own caller, and each of a
// dead caller's jobs goes without the others' run.
func TestASharedRunOutlivesItsCaller(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	lead := model.Job{ID: "lead", State: model.StateRunning, Rerun: model.RerunBeforeStart, CreatedAt: time.Now()}
	shares := model.Job{ID: "shares", State: model.StateQueued, Rerun: model.RerunBeforeStart, AttachedTo: "lead", CreatedAt: time.Now()}
	for _, j := range []model.Job{lead, shares} {
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endSilentLocked(lead, ReasonCallerGone) {
		t.Error("ended a run another caller shares")
	}
	if !c.endSilentLocked(shares, ReasonCallerGone) || !c.endSilentLocked(lead, ReasonCallerGone) {
		t.Error("left a job nobody waits for")
	}
	for _, id := range []string{"lead", "shares"} {
		if j, _, _ := c.store.GetJob(id); j.State != model.StateCancelled || j.Reason != ReasonCallerGone {
			t.Errorf("%s is %s (%s)", id, j.State, j.Reason)
		}
	}
}
