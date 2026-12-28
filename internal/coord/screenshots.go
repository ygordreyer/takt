package coord

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
)

// A failed browser test (Rails system tests, Capybara) saves screenshots
// in the job's checkout on its worker and names them in its log, where the
// agent that ran it can't open them. Takt brings back the ones the end of
// the log names, at most maxFailScreenshots, as artifacts, with what the
// job declared (--artifact) itself.

// maxFailScreenshots bounds how many screenshots one failed job brings back.
const maxFailScreenshots = 10

// screenshotPath matches a screenshot or page dump a failed test names:
// "[Screenshot Image]: /work/tmp/screenshots/failures_test_x.png",
// "Image screenshot: file:///app/tmp/capybara/screenshot_1.png". Group 1
// is its path from tmp/ on, which is how it lies in the checkout.
var screenshotPath = regexp.MustCompile(`(?:^|[\s/'"(\[=:])(tmp/(?:screenshots|capybara)/[^\s'"()\[\]*?]+\.(?:png|jpe?g|html))`)

// screenshotPaths are the screenshots a log names, relative to the
// directory the job was submitted from, at most maxFailScreenshots, each
// once, in the order the log names them.
func screenshotPaths(log string) []string {
	var out []string
	for _, m := range screenshotPath.FindAllStringSubmatch(log, -1) {
		p := path.Clean(m[1])
		if strings.Contains(p, "..") || slices.Contains(out, p) {
			continue
		}
		out = append(out, p)
		if len(out) == maxFailScreenshots {
			break
		}
	}
	return out
}

// bringBackArtifacts collects j's artifacts from m, says in its log what
// came back, and returns the files and the tarball's file for the jobs
// attached to it (the caller removes it).
func (c *Coordinator) bringBackArtifacts(ctx context.Context, m model.Machine, j model.Job, logFile io.Writer) (collected []string, archive string, err error) {
	if len(j.Artifacts) == 0 {
		return nil, "", nil
	}
	collected, kept, archive, err := c.collectArtifacts(ctx, m, j)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(logFile, "\ntakt: warning collecting artifacts: %v\n", err)
	case len(collected) > 0 && kept:
		_, _ = fmt.Fprintf(logFile, "\ntakt: %d artifact(s) ready for %s: %s (takt run and takt wait write them there; takt artifacts %s does for a detached job)\n", len(collected), j.WorkDir, strings.Join(collected, ", "), j.ID)
	case len(collected) > 0:
		_, _ = fmt.Fprintf(logFile, "\ntakt: collected %d artifact(s): %s\n", len(collected), strings.Join(collected, ", "))
	}
	return collected, archive, err
}

// failedRunArtifacts brings back what a failed job declared and the
// screenshots its log names. wanted is its artifact patterns with those
// screenshots added; hints say how to get the screenshots that didn't come
// back. A --here job ran in its own checkout, where they already are.
func (c *Coordinator) failedRunArtifacts(ctx context.Context, m model.Machine, j model.Job, tail string, logFile io.Writer) (archive string, wanted, hints []string) {
	if j.Here || j.WorkDir == "" {
		return "", j.Artifacts, nil
	}
	shots := screenshotPaths(tail)
	wanted = slices.Clone(j.Artifacts)
	for _, s := range shots {
		if !slices.Contains(wanted, s) {
			wanted = append(wanted, s)
		}
	}
	if len(wanted) == 0 {
		return "", nil, nil
	}
	aj := j
	aj.Artifacts = wanted
	collected, archive, _ := c.bringBackArtifacts(ctx, m, aj, logFile)
	var missing []string
	for _, s := range shots {
		if !slices.Contains(collected, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		hints = append(hints, fmt.Sprintf("the log names screenshots Takt couldn't bring back (%s): run it again with --artifact '%s/*'", missing[0], path.Dir(missing[0])))
	}
	return archive, wanted, hints
}

// logTail is the last n bytes of the log at path, "" when there is none.
func logTail(path string, n int64) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		if _, err := f.Seek(st.Size()-n, io.SeekStart); err != nil {
			return ""
		}
	}
	b, _ := io.ReadAll(io.LimitReader(f, n))
	return joblog.Plain(string(b))
}
