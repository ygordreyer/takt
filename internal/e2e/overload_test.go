//go:build !windows

package e2e

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// Other work overloads one of two machines, then both. Jobs go to the one
// that is free. With none free they wait, status says why, and once they
// waited long enough they start, one at a time, the first where it is least
// bad.
func TestJobsAvoidOverloadedMachines(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Linux says itself how long work waits for a processor")
	}
	f := newFleet(t)
	leaves := func(name string, pct int) {
		if err := os.WriteFile(filepath.Join(f.dir, "share-"+name), []byte(strconv.Itoa(pct)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	overloaded := func(name string, want bool) {
		t.Helper()
		f.until("the coordinator hears of "+name, time.Minute, func() bool {
			m, _ := f.machine(name)
			why, _ := m.CPUOverloaded()
			return m.CPUCheck != nil && m.CPUCheck.SharePct != nil && (why != "") == want
		})
	}
	leaves("m1", 10)
	leaves("m2", 100)
	for _, name := range []string{"m1", "m2"} {
		f.addWorker(&machine{name: name, env: []string{"TAKT_TEST_CPU_SHARE=" + name + "=" + filepath.Join(f.dir, "share-"+name)}})
	}
	overloaded("m1", true)
	overloaded("m2", false)
	for range 6 {
		if j := f.wait(f.submit("true")); j.State != model.StateDone || j.Machine != "m2" {
			t.Errorf("with m1 overloaded a job ended %s on %q (%s)", j.State, j.Machine, j.Reason)
		}
	}

	leaves("m2", 25)
	overloaded("m2", true)
	began := time.Now()
	var ids []string
	for _, name := range []string{"first", "second", "third"} {
		ids = append(ids, f.submit("sleep 20; echo "+name, "--name", name))
	}
	time.Sleep(2 * time.Second)
	out, errOut, code := f.takt("status", "--verbose")
	f.must(out, errOut, code)
	for _, want := range []string{
		"m1: overloaded by other work (a job would get about 10% of a processor)",
		"m2: overloaded by other work (a job would get about 25% of a processor)",
		"Processor: slowed by other work: a job would get about 10% of a processor",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status doesn't say %q:\n%s", want, out)
		}
	}
	f.until("the first two start", 5*time.Minute, func() bool {
		return f.job(ids[0]).State == model.StateRunning && f.job(ids[1]).State == model.StateRunning
	})
	if waited := time.Since(began); waited < 170*time.Second {
		t.Errorf("they started after %s", waited)
	}
	if a, b, c := f.job(ids[0]), f.job(ids[1]), f.job(ids[2]); a.Machine != "m2" || b.Machine != "m1" || c.State != model.StateQueued {
		t.Errorf("the first on %q, the second on %q, the third %s", a.Machine, b.Machine, c.State)
	}
	if j := f.wait(ids[2]); j.State != model.StateDone || j.StartedAt.Before(f.job(ids[0]).EndedAt) && j.StartedAt.Before(f.job(ids[1]).EndedAt) {
		t.Errorf("the third ended %s, and started beside another", j.State)
	}
}
