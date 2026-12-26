//go:build !windows

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// crashCoordinator kills the coordinator and starts it again.
func (f *fleet) crashCoordinator() {
	f.t.Helper()
	kill(f.coord)
	f.restartCoordinator()
	f.until("the coordinator answers", 60*time.Second, func() bool {
		_, err := f.client.Machines(f.t.Context())
		return err == nil
	})
}

// outputOf is what `takt logs` writes to stdout for job id once it is over.
func (f *fleet) outputOf(id string) string {
	f.t.Helper()
	if j := f.wait(id); j.State != model.StateDone || j.Attempt() != 0 {
		f.t.Fatalf("job %s: %s (%s), attempt %d", id, j.State, j.Reason, j.Attempt())
	}
	out, errOut, code := f.takt("logs", id)
	if code != 0 {
		f.t.Fatalf("takt logs: exit %d: %s", code, errOut)
	}
	return out
}

// A job that prints only at its end keeps that output when its worker and
// then the coordinator crash meanwhile: Takt's note of the dropped link is
// all its log has by then, and no output of the job's.
func TestAQuietJobKeepsItsOutputAcrossTwoCrashes(t *testing.T) {
	t.Setenv(offlineEnv, "2m") // as in a real one
	f := newFleet(t, "m1")
	goOn := filepath.Join(f.dir, "go-on")
	id := f.submit(f.hit("quiet")+" >/dev/null; "+untilThere(goOn)+"; echo finished", "--mem", "64M", "--no-cache")
	f.until("the job runs", 120*time.Second, func() bool { return f.count("quiet") == 1 })
	kill(f.machines["m1"].cmd)
	f.until("the link dropped", 60*time.Second, func() bool { return strings.Contains(f.jobLog(f.job(id)), "the link to m1 dropped") })
	f.startWorker("m1")
	f.untilOnline("m1")
	f.crashCoordinator()
	f.untilOnline("m1")
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := f.outputOf(id); out != "finished\n" || f.count("quiet") != 1 {
		t.Errorf("stdout %q after %d starts, want %q after 1", out, f.count("quiet"), "finished\n")
	}
}

// A coordinator that crashes again and again while a job prints without a
// pause ends with each of its lines once, in order, for who follows it too.
func TestCrashesInTheMiddleOfOutputLoseAndDoubleNothing(t *testing.T) {
	t.Setenv(offlineEnv, "2m")
	f := newFleet(t, "m1")
	over := filepath.Join(f.dir, "over")
	id := f.submit(fmt.Sprintf(`i=0; while [ ! -e %s ]; do i=$((i+1)); echo "line $i"; done; echo $i >%s.lines`, over, over), "--mem", "64M", "--no-cache")
	type followed struct {
		out, errOut string
		code        int
	}
	follow := make(chan followed, 1)
	go func() {
		var r followed
		r.out, r.errOut, r.code = f.takt("logs", "--follow", id)
		follow <- r
	}()
	for range 6 {
		size := 0
		f.until("output arrives", 120*time.Second, func() bool {
			now := len(f.jobLog(f.job(id)))
			grew := size > 0 && now > size
			size = now
			return grew
		})
		f.crashCoordinator()
	}
	if err := os.WriteFile(over, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out := f.outputOf(id)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for i, line := range lines {
		if want := fmt.Sprintf("line %d", i+1); line != want {
			t.Fatalf("line %d of %d is %q", i+1, len(lines), line)
		}
	}
	raw, _ := os.ReadFile(over + ".lines")
	if wrote := trim(string(raw)); wrote != fmt.Sprint(len(lines)) {
		t.Errorf("%d lines, the job wrote %s", len(lines), wrote)
	}
	if r := <-follow; r.code != 0 || r.out != out {
		t.Errorf("takt logs --follow: exit %d with %d bytes of %d, stderr %s", r.code, len(r.out), len(out), r.errOut)
	}
}
