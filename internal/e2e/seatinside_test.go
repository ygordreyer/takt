//go:build !windows

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// inner is a command that runs takt run inside a job, with its exit code
// and what it says kept in files named after the inner job.
func (f *fleet) inner(name, command string, flags ...string) string {
	out := filepath.Join(f.dir, "inner-"+name)
	return taktBin + " run --cores 1 --mem 64M --isolation native --feature " + hostFeature() + " --name " + name + " " +
		strings.Join(flags, " ") + " -- " + command + " >" + out + " 2>&1; echo $? >" + out + ".exit"
}

func (f *fleet) innerEnd(name string) (exit, said string) {
	raw, _ := os.ReadFile(filepath.Join(f.dir, "inner-"+name+".exit"))
	text, _ := os.ReadFile(filepath.Join(f.dir, "inner-"+name))
	return strings.TrimSpace(string(raw)), string(text)
}

func (f *fleet) seatsHeld() int {
	held, err := f.client.SeatHolders(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return len(held)
}

// A job that holds the only seat starts one that needs it too. Both end.
func TestAJobInsideASeatHolderRunsUnderItsSeat(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	f.must(f.takt("fleet", "set", "--seats", "one=1,other=1"))
	run := func(name, script string, flags ...string) model.Job {
		t.Helper()
		id := f.submit(script, append([]string{"--name", name}, flags...)...)
		f.until(name+" is over", 90*time.Second, func() bool { return f.job(id).State.Terminal() })
		return f.job(id)
	}
	seat := []string{"--seat", "one=1"}
	find := func(name string) model.Job {
		t.Helper()
		st, err := f.client.Status(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, list := range [][]model.Job{st.Running, st.Queued, st.Recent} {
			for _, j := range list {
				if j.Kind == name {
					return j
				}
			}
		}
		t.Fatalf("no job %s", name)
		return model.Job{}
	}

	// One inside the other, three deep.
	deepest := f.inner("deepest", f.hit("deepest"), seat...)
	script := filepath.Join(f.dir, "middle.sh")
	if err := os.WriteFile(script, []byte(deepest+"\n"+f.hit("middle")+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outer := run("outer", f.inner("middle", "sh "+script, seat...), seat...)
	for _, name := range []string{"middle", "deepest"} {
		exit, said := f.innerEnd(name)
		if exit != "0" || f.count(name) != 1 {
			t.Fatalf("%s: exit %s, ran %d times: %s", name, exit, f.count(name), said)
		}
		if j := find(name); j.Machine != outer.Machine {
			t.Errorf("%s ran on %s, the outer one on %s", name, j.Machine, outer.Machine)
		}
	}

	// Two inside at once take turns.
	both := "(" + f.inner("turn1", "sh -c '"+f.beating("turn1", 1)+"'", seat...) + ") & (" +
		f.inner("turn2", "sh -c '"+f.beating("turn2", 1)+"'", seat...) + ") & wait"
	run("turns", both, seat...)
	for _, name := range []string{"turn1", "turn2"} {
		if exit, said := f.innerEnd(name); exit != "0" || f.ran(name) != 1 {
			t.Errorf("%s: exit %s, ran %d times: %s", name, exit, f.ran(name), said)
		}
	}

	// It can't run where the seat is, or needs more than the outer one has.
	for _, name := range []string{"elsewhere", "toomany"} {
		started := time.Now()
		flags := []string{"--seat", "one=1", "--machine", "m2"}
		if name == "toomany" {
			f.must(f.takt("fleet", "set", "--seats", "one=2,other=1"))
			flags = []string{"--seat", "one=2"}
		}
		o := run("outer-"+name, f.inner(name, f.hit(name), flags...), "--seat", "one=1", "--machine", "m1")
		exit, said := f.innerEnd(name)
		if exit != "75" || !strings.Contains(said, o.ID) || f.count(name) != 0 {
			t.Errorf("%s: exit %s, ran %d times: %s", name, exit, f.count(name), said)
		}
		t.Logf("%s: %s", name, said)
		if took := time.Since(started); took > 25*time.Second {
			t.Errorf("%s took %s", name, took)
		}
	}
	f.must(f.takt("fleet", "set", "--seats", "one=1,other=1"))

	// Two outer jobs, each with the seat the other's inner one wants.
	a := f.submit(f.meet("a", "b")+f.inner("wants-other", f.hit("wants-other"), "--seat", "other=1"), "--seat", "one=1", "--name", "a")
	b := f.submit(f.meet("b", "a")+f.inner("wants-one", f.hit("wants-one"), "--seat", "one=1"), "--seat", "other=1", "--name", "b")
	f.until("both are over", 90*time.Second, func() bool { return f.job(a).State.Terminal() && f.job(b).State.Terminal() })
	refused := 0
	for _, name := range []string{"wants-other", "wants-one"} {
		exit, said := f.innerEnd(name)
		switch {
		case exit == "75" && f.count(name) == 0 && strings.Contains(said, "job "):
			refused++
			t.Logf("%s: %s", name, said)
		case exit != "0" || f.count(name) != 1:
			t.Errorf("%s: exit %s, ran %d times: %s", name, exit, f.count(name), said)
		}
	}
	if refused != 1 {
		t.Errorf("%d of the two were refused", refused)
	}

	// The seat is free only once the inner job is over too.
	id := f.submit(f.inner("left", "sh -c '"+f.beating("left", 6)+"'", "--detach", "--seat", "one=1")+"; while ! grep -q running "+f.dir+"/go; do sleep 0.1; done",
		"--seat", "one=1", "--name", "leaves")
	f.until("the inner one runs", 60*time.Second, func() bool { return f.ran("left") == 1 })
	if err := os.WriteFile(filepath.Join(f.dir, "go"), []byte("running"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.wait(id)
	next := f.submit(f.beating("next", 1), "--seat", "one=1", "--name", "next")
	if end := f.wait(next); end.State != model.StateDone {
		t.Errorf("next ended %s (%s)", end.State, end.Reason)
	}
	f.noOverlap("an outer job that ended first")
	f.until("every seat is free", 30*time.Second, func() bool { return f.seatsHeld() == 0 })
}

// meet waits until the job other is as far as this one.
func (f *fleet) meet(name, other string) string {
	return "touch " + f.dir + "/at-" + name + "; while [ ! -e " + f.dir + "/at-" + other + " ]; do sleep 0.1; done; "
}
