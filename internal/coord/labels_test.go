package coord

import (
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func labelFleet(t *testing.T) *Coordinator {
	t.Helper()
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for _, name := range []string{"open", "home"} {
		m := model.Machine{Name: name, OS: "linux", Arch: "amd64", Cores: 8, MemTotalMB: 16384, MemAvailMB: 16384, Online: true, ChecksLabels: true,
			Features: []string{"linux", "amd64", "on:" + name}}
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestAJobNoMachineAcceptsIsRefusedAtSubmit(t *testing.T) {
	c := labelFleet(t)
	for _, name := range []string{"open", "home"} {
		if err := c.SetAcceptLabels(name, []string{"personal"}, "a test"); err != nil {
			t.Fatal(err)
		}
	}
	for _, labels := range [][]string{nil, {"work"}} {
		if _, err := c.Submit(model.Job{Command: "true", Labels: labels}); err == nil || !strings.Contains(err.Error(), "accepts only jobs labelled personal") {
			t.Errorf("labelled %v: %v", labels, err)
		}
	}
	if _, err := c.Submit(model.Job{Command: "true", Labels: []string{"Personal"}}); err != nil {
		t.Error(err)
	}
	if err := c.SetAcceptLabels("open", nil, "a test"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(model.Job{Command: "true", Labels: []string{"work"}, PinMachine: "home"}); err == nil {
		t.Error("--machine sent a job past the machine's list")
	}
}

// Stale probes, a rename and a new coordinator keep the list.
func TestAMachineKeepsItsList(t *testing.T) {
	c := labelFleet(t)
	stale, _, _ := c.store.GetMachine("home")
	if err := c.SetAcceptLabels("home", []string{"personal"}, "a test"); err != nil {
		t.Fatal(err)
	}
	stale.LastProbeAt = time.Now()
	if err := c.store.UpsertMachine(stale); err != nil {
		t.Fatal(err)
	}
	if err := c.store.RenameMachine("home", "attic"); err != nil {
		t.Fatal(err)
	}
	m, _, _ := c.store.GetMachine("attic")
	if !slices.Equal(m.AcceptLabels, []string{"personal"}) || !m.AcceptLabelsSet {
		t.Fatalf("after a stale probe and a rename: %v", m.AcceptLabels)
	}

	fresh := labelFleet(t) // knows nothing, and the worker says what it accepts
	cur, _, _ := fresh.store.GetMachine("home")
	fresh.settleAcceptLabels(cur, []string{"personal"}, true)
	if m, _, _ := fresh.store.GetMachine("home"); !slices.Equal(m.AcceptLabels, []string{"personal"}) {
		t.Fatalf("a new coordinator took the list for %v", m.AcceptLabels)
	}
}

func TestAMachineLearnsNothingOfJobsItRefuses(t *testing.T) {
	c := labelFleet(t)
	if err := c.SetAcceptLabels("home", []string{"personal"}, "a test"); err != nil {
		t.Fatal(err)
	}
	st := model.StatusSummary{
		Running: []model.Job{{ID: "a", Labels: []string{"work"}}, {ID: "b", Labels: []string{"personal"}}},
		Recent:  []model.Job{{ID: "c"}, {ID: "d", Submitter: "home"}},
		Uploads: []model.Upload{{Submitter: "open"}},
	}
	c.hideUnknown(&st, "home")
	if len(st.Running) != 1 || st.Running[0].ID != "b" || len(st.Recent) != 1 || st.Recent[0].ID != "d" || len(st.Uploads) != 0 {
		t.Errorf("it learns %+v", st)
	}
}

func TestLabelsSplitSharedRuns(t *testing.T) {
	j := model.Job{Command: "x", GitCommit: "c"}
	plain := dedupeKey(j)
	j.Labels = []string{"work"}
	if dedupeKey(j) == plain {
		t.Error("a labelled job shares an unlabelled one's run")
	}
}
