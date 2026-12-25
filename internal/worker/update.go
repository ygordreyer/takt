package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/selfupdate"
)

// A worker runs its coordinator's build. selfUpdate asks the coordinator
// for its version each minute, and updatePlan decides how this machine gets
// it (internal/selfupdate): from the package manager that owns the program,
// by replacing the program itself where nothing owns it, or not at all, in
// which case the machine says why in takt status and takt doctor (a
// readiness note) and in its log.

// updateFacts is what this machine knows for selfupdate.Decide.
func updateFacts(exe, want string) selfupdate.Facts {
	owner := selfupdate.Detect(exe, selfupdate.System{})
	f := selfupdate.Facts{Current: model.BuildVersion, Want: want, Owner: owner, HasKey: selfupdate.HasKey()}
	if owner.Manager == selfupdate.Homebrew {
		f.CanRun = os.Geteuid() != 0 // Homebrew refuses root
	} else {
		f.CanRun = runtime.GOOS != "windows" && os.Geteuid() == 0
	}
	if sys, ok := paths.SystemInstall(); ok && runtime.GOOS == "linux" && sys.Packaged != "" {
		// takt-worker.service runs takt system repair as root before each
		// start, which takes the worker's request (sysinstall's units).
		f.Helper = true
	}
	return f
}

// The update note: why this machine doesn't run its coordinator's build.
var (
	updateMu    sync.Mutex
	updateNote  *model.ReadyItem
	upgrade     string
	updateTried = map[string]time.Time{} // a package manager asked for this version, when
)

// noteUpdate says, in the machine's readiness and once in its log, why it
// can't update to want; with detail "" it clears the note.
func noteUpdate(want, detail, fix string) {
	updateMu.Lock()
	defer updateMu.Unlock()
	upgrade = ""
	if detail == "" {
		updateNote = nil
		return
	}
	item := model.ReadyItem{What: "update to " + want, Detail: detail, Fix: fix}
	if updateNote == nil || *updateNote != item {
		line := "takt worker: can't update to " + want + ": " + detail
		if fix != "" {
			line += " (to update it: " + fix + ")"
		}
		fmt.Fprintln(os.Stderr, line)
	}
	updateNote = &item
}

func addUpdateStatus(m *model.Machine) {
	updateMu.Lock()
	defer updateMu.Unlock()
	m.Upgrade = upgrade
	if updateNote != nil {
		m.Readiness = append(m.Readiness, *updateNote)
	}
}

func upgradeProgress(percent int) {
	updateMu.Lock()
	defer updateMu.Unlock()
	updateNote = nil
	upgrade = "Upgrading…"
	if percent > 0 && percent < 100 {
		upgrade += fmt.Sprintf(" %d%%", percent)
	}
}

// triedLately says whether this worker asked its package manager for want
// within selfupdate.RetryAfter; if not, it records that it asks now.
func triedLately(want string) bool {
	updateMu.Lock()
	defer updateMu.Unlock()
	if t, ok := updateTried[want]; ok && time.Since(t) < selfupdate.RetryAfter {
		return true
	}
	updateTried[want] = time.Now()
	return false
}

// selfUpdate brings this worker to the coordinator's build, and reports
// whether it should exit for its service to start the new one.
func selfUpdate(ctx context.Context, cfg link.WorkerConfig, exe string, startup bool) bool {
	client := &http.Client{Timeout: 2 * time.Minute, Transport: link.PinnedTransport(cfg.Pin)}
	get := func(path string) (*http.Response, error) {
		return getFromCoordinator(ctx, client, cfg, path)
	}
	resp, err := get("/version")
	if err != nil {
		return false
	}
	v, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	resp.Body.Close()
	want := strings.TrimSpace(string(v))
	if selfupdate.Off() {
		if resp.StatusCode != http.StatusOK || want == "" || want == model.BuildVersion {
			noteUpdate(want, "", "")
			return false
		}
		detail, fix := selfupdate.OffNote(model.BuildVersion, want)
		noteUpdate(want, detail, fix)
		return false
	}
	if want == "" || want == model.BuildVersion || selfupdate.IsDevelopment(model.BuildVersion) {
		noteUpdate(want, "", "")
		return false
	}
	if windowsSetupBuilding() {
		// Restarting would end the build with this process and waste it
		// (they take up to half an hour): update once it is done.
		return false
	}
	f := updateFacts(exe, want)
	if f.Owner.Packaged() && buildVersion(f.Owner.Path) == want {
		// Someone had the package manager install it (the AUR helper, the
		// command takt status gave): this process still runs the old build.
		noteUpdate(want, "", "")
		fmt.Fprintf(os.Stderr, "takt worker: %s is takt %s now; restarting into it\n", f.Owner.Path, want)
		return true
	}
	plan := selfupdate.Decide(f)
	switch plan.Action {
	case selfupdate.Stay:
		noteUpdate(want, "", "")
		return false
	case selfupdate.Blocked:
		noteUpdate(want, plan.Detail, plan.Fix)
		return false
	case selfupdate.Ask:
		if !askRootForPackage(want) {
			return false
		}
		// The service runs the package manager before the next worker links.
		_, _ = postToCoordinator(cfg, "/worker/upgrading", nil)
		return true
	case selfupdate.Query, selfupdate.Install:
		if triedLately(want) {
			return false // the note from the last try stands
		}
		upgradeProgress(0)
		if startup {
			_, _ = postToCoordinator(cfg, "/worker/upgrading", nil)
		}
		res := selfupdate.Apply(ctx, f.Owner, model.BuildVersion, want, selfupdate.System{})
		if !res.OK {
			noteUpdate(want, res.Detail, res.Fix)
			return false
		}
		noteUpdate(want, "", "")
		fmt.Fprintf(os.Stderr, "takt worker: %s; restarting into it\n", res.Detail)
		return true
	}
	if startup {
		_, _ = postToCoordinator(cfg, "/worker/upgrading", nil)
	}
	return replaceSelf(ctx, get, exe, want, plan.Verified)
}

// askRootForPackage leaves the request for root's takt system repair, which
// runs before the service starts the worker again, unless root answered for
// this version lately.
func askRootForPackage(want string) bool {
	sys, _ := paths.SystemInstall()
	if r, ok := selfupdate.ReadResult(sys.State); ok && !r.OK && r.Fresh(want, time.Now()) {
		noteUpdate(want, r.Detail, r.Fix)
		return false
	}
	if err := selfupdate.WriteRequest(sys.State, want); err != nil {
		noteUpdate(want, "couldn't ask for it: "+err.Error(), "")
		return false
	}
	fmt.Fprintf(os.Stderr, "takt worker: restarting so its service has the package manager install takt %s\n", want)
	return true
}

// replaceSelf puts the coordinator's build in place of this one
// (installUpdate): from its release, checked against the release's signed
// checksums (verified), or a development build from the coordinator.
func replaceSelf(ctx context.Context, get func(string) (*http.Response, error), exe, want string, verified bool) bool {
	upgradeProgress(0)
	download := func(name, dst string) error {
		resp, err := get("/bin/" + name)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Takt-Version") != want {
			return fmt.Errorf("%s: %s, version %q", name, resp.Status, resp.Header.Get("X-Takt-Version"))
		}
		if err := writeBuild(dst, selfupdate.WithProgress(resp, upgradeProgress)); err != nil {
			return err
		}
		// The coordinator names its own version; a build it keeps from
		// another (a deploy's, left behind) would have this worker update
		// again each time it starts. (Windows checks once the build has its
		// .exe name: installUpdate.)
		if name == ownBuild() && runtime.GOOS != "windows" {
			if got := buildVersion(dst); got != want {
				_ = os.Remove(dst)
				return fmt.Errorf("the coordinator's %s says it is %q, not %s", name, got, want)
			}
		}
		return nil
	}
	if verified {
		key, err := selfupdate.PublicKey()
		if err != nil {
			noteUpdate(want, err.Error(), "")
			return false
		}
		// Straight from the release, not through the coordinator's link: the
		// signature is what vouches for it.
		fetch := &selfupdate.Fetcher{Client: &http.Client{Timeout: 5 * time.Minute}, Key: key, Progress: upgradeProgress}
		download = func(name, dst string) error {
			bin, err := fetch.Build(ctx, want, name)
			if err != nil {
				return err
			}
			if err := writeBuild(dst, bytes.NewReader(bin)); err != nil {
				return err
			}
			if name == ownBuild() && runtime.GOOS != "windows" {
				if got := buildVersion(dst); got != want {
					_ = os.Remove(dst)
					return fmt.Errorf("release %s's %s says it is %q", want, name, got)
				}
			}
			return nil
		}
	}
	if err := installUpdate(exe, want, download); err != nil {
		if errors.Is(err, errUpdateLater) {
			noteUpdate(want, "", "")
		} else {
			noteUpdate(want, "couldn't replace itself: "+err.Error(), "")
		}
		return false
	}
	noteUpdate(want, "", "")
	fmt.Fprintf(os.Stderr, "takt worker: updated %s -> %s\n", model.BuildVersion, want)
	return true
}

// writeBuild writes a build to dst, executable; nothing stays at dst when
// it fails.
func writeBuild(dst string, r io.Reader) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

// buildVersion is the version the program at path says it is.
func buildVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
