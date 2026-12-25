package coord

import (
	"context"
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
	c := &Coordinator{waiters: map[string][]chan model.Job{"waited": {nil}}}
	jobs := []model.Job{{ID: "gone"}, {ID: "waited"}, {ID: "local", SubmitterPID: 1}, {ID: "detached", Detached: true}, {ID: "new"}}
	if s := c.silentCallersLocked(jobs[:4]); s["gone"] {
		t.Error("silent at first sight")
	}
	if len(c.aloneSince) != 1 {
		t.Errorf("counts for %v", c.aloneSince)
	}
	c.aloneSince["gone"] = time.Now().Add(-callerLease)
	if s := c.silentCallersLocked(jobs); !s["gone"] || s["waited"] || s["local"] || s["detached"] || s["new"] {
		t.Errorf("silent: %v", s)
	}
	c.waiters["gone"] = c.waiters["waited"]
	c.silentCallersLocked(jobs)
	delete(c.waiters, "gone")
	if s := c.silentCallersLocked(jobs); s["gone"] {
		t.Error("a caller that came back didn't get the whole lease again")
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
	if c.endSilentLocked(lead) {
		t.Error("ended a run another caller shares")
	}
	if !c.endSilentLocked(shares) || !c.endSilentLocked(lead) {
		t.Error("left a job nobody waits for")
	}
	for _, id := range []string{"lead", "shares"} {
		if j, _, _ := c.store.GetJob(id); j.State != model.StateCancelled || j.Reason != ReasonCallerGone {
			t.Errorf("%s is %s (%s)", id, j.State, j.Reason)
		}
	}
}
