package coord

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func TestScreenshotPathsAFailedTestNames(t *testing.T) {
	log := `Error:
ChatFormUploadTest#test_uploads_a_file:
[Screenshot Image]: /work/tmp/screenshots/failures_test_uploads_a_file.png
[Screenshot HTML]: /work/tmp/screenshots/failures_test_uploads_a_file.html
[Screenshot]: tmp/screenshots/failures_test_older_rails.png
Image screenshot: file:///app/tmp/capybara/screenshot_2026-12-03-10-00-00.123.png
again: /work/tmp/screenshots/failures_test_uploads_a_file.png
not a screenshot: tmp/cache/bootsnap.png, tmp/screenshots/*.png, ../tmp/screenshots/x.txt
`
	got := screenshotPaths(log)
	want := []string{
		"tmp/screenshots/failures_test_uploads_a_file.png",
		"tmp/screenshots/failures_test_uploads_a_file.html",
		"tmp/screenshots/failures_test_older_rails.png",
		"tmp/capybara/screenshot_2026-12-03-10-00-00.123.png",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	var many strings.Builder
	for i := range 30 {
		many.WriteString("[Screenshot Image]: /w/tmp/screenshots/f" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".png\n")
	}
	if n := len(screenshotPaths(many.String())); n != maxFailScreenshots {
		t.Fatalf("%d screenshots, at most %d", n, maxFailScreenshots)
	}
}

// A failed system test's screenshots come back from the worker's checkout
// as artifacts, with what the job declared; one that can't be brought
// back gets the --artifact flag to run it again with.
func TestAFailedRunBringsBackTheScreenshotsItsLogNames(t *testing.T) {
	hostJobs(t)
	cache := t.TempDir()
	t.Setenv("TAKT_CACHE_DIR", cache)
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	linkWorker(t, c, "workstation", true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	j := model.Job{ID: "20261203-120000-abcdef01", RepoID: "repo-1", SnapshotRef: "refs/takt/snap-1", WorkDir: t.TempDir(), Artifacts: []string{"log/test.log"}}
	checkout := filepath.Join(cache, "worktrees", j.RepoID, j.ID)
	for rel, body := range map[string]string{"tmp/screenshots/failures_test_x.png": "png-x", "log/test.log": "log", "tmp/screenshots/unnamed.png": "other"} {
		p := filepath.Join(checkout, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tail := "Failure:\n[Screenshot Image]: /work/tmp/screenshots/failures_test_x.png\n"
	archive, wanted, hints := c.failedRunArtifacts(ctx, model.Machine{Name: "workstation"}, j, tail, io.Discard)
	if archive == "" || len(hints) != 0 {
		t.Fatalf("archive %q, hints %q", archive, hints)
	}
	if !slices.Equal(wanted, []string{"log/test.log", "tmp/screenshots/failures_test_x.png"}) {
		t.Fatalf("wanted %q", wanted)
	}
	if b, _ := os.ReadFile(filepath.Join(j.WorkDir, "tmp", "screenshots", "failures_test_x.png")); string(b) != "png-x" {
		t.Fatalf("the screenshot didn't come back: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(j.WorkDir, "log", "test.log")); string(b) != "log" {
		t.Fatalf("the declared artifact didn't come back: %q", b)
	}
	if _, err := os.Stat(filepath.Join(j.WorkDir, "tmp", "screenshots", "unnamed.png")); err == nil {
		t.Fatal("a screenshot the log doesn't name came back")
	}

	// One that isn't there: the flag to run it again with.
	_, _, hints = c.failedRunArtifacts(ctx, model.Machine{Name: "workstation"}, j, "[Screenshot Image]: /work/tmp/capybara/gone.png\n", io.Discard)
	if len(hints) != 1 || !strings.Contains(hints[0], "--artifact 'tmp/capybara/*'") {
		t.Fatalf("hints %q", hints)
	}

	// A --here job ran in its checkout: nothing to bring back.
	j.Here = true
	if archive, _, hints := c.failedRunArtifacts(ctx, model.Machine{Name: "workstation"}, j, tail, io.Discard); archive != "" || hints != nil {
		t.Fatalf("--here: %q, %q", archive, hints)
	}
}
