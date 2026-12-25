//go:build !windows

package e2e

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

// A hundred jobs labelled work, on a fleet where one machine accepts only
// personal ones: that machine's disk holds nothing of any of them, and its
// own takt command knows of none.
func TestAMachineGetsNothingOfJobsItRefuses(t *testing.T) {
	f := newFleet(t, "m1", "m2")
	f.must(f.takt("machine", "set", "m2", "--accept-labels", "personal"))
	const marker = "kept-from-m2"
	if err := os.WriteFile(filepath.Join(f.repo, "source.txt"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}

	const jobs = 100
	var ids []string
	for i := range jobs {
		flags := []string{"--label", "work", "--name", fmt.Sprintf("%s-%d", marker, i)}
		if i%4 == 0 {
			flags = flags[2:] // a job that says nothing of itself is refused too
		}
		ids = append(ids, f.submit(fmt.Sprintf("grep -q %s source.txt && echo %s-%d", marker, marker, i), flags...))
	}
	repo := ""
	for _, id := range ids {
		j := f.wait(id)
		if j.State != model.StateDone || j.Machine != "m1" {
			t.Errorf("%s ended %s on %q (%s)", id, j.State, j.Machine, j.Reason)
		}
		repo = j.RepoID
	}

	files, bytes := 0, 0
	home := f.machines["m2"].home
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		raw, _ := os.ReadFile(p)
		files++
		for _, id := range append([]string{marker, repo}, ids...) {
			if strings.Contains(p, id) || strings.Contains(string(raw), id) {
				t.Errorf("%s holds something of a refused job", p)
				bytes += len(raw)
				break
			}
		}
		return nil
	})
	for _, dir := range []string{"jobs", "repos", "mirrors", "worktrees"} {
		if entries, _ := os.ReadDir(filepath.Join(filepath.Dir(f.machines["m2"].jobsDir()), dir)); len(entries) > 0 {
			t.Errorf("%s on m2 isn't empty: %v", dir, entries)
		}
	}
	t.Logf("%d jobs ran on m1; of %d files on m2, %d bytes are of those jobs", jobs, files, bytes)

	asM2 := func(args ...string) string {
		out, errOut, _ := f.taktAs("m2", args...)
		return out + errOut
	}
	if out := asM2("status", "--json"); strings.Contains(out, marker) || !strings.Contains(out, `"m1"`) {
		t.Errorf("m2's status: %.600s", out)
	}
	if out := asM2("logs", ids[1]); strings.Contains(out, marker) {
		t.Errorf("m2 read a refused job's log: %s", out)
	}

	// The machine itself takes the jobs it accepts.
	if j := f.wait(f.submit("echo mine", "--label", "personal", "--machine", "m2")); j.State != model.StateDone || j.Machine != "m2" {
		t.Errorf("a personal job ended %s on %q (%s)", j.State, j.Machine, j.Reason)
	}
	if _, errOut, code := f.takt("run", "--detach", "--label", "work", "--machine", "m2", "--isolation", "native", "--", "true"); code == 0 || !strings.Contains(errOut, "accepts only jobs labelled personal") {
		t.Errorf("--machine m2: exit %d, %s", code, errOut)
	}
}
