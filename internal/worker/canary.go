package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/selfupdate"
)

// A canary job runs with a staged takt build before it goes live: the
// worker spawns the job's runner from the staged binary, so everything the
// runner does (containers, users, sidecars, the Mac's VMs) is the new code,
// while the live worker and coordinator keep running the old one. The
// coordinator serves staged builds at /bin/canary/takt-<os>-<arch>.

var canaryVersion = regexp.MustCompile(`^[0-9A-Za-z.+_-]{1,64}$`)

// CanaryStagingDir is where deploy-local stages builds on the coordinator.
func CanaryStagingDir() string {
	return filepath.Join(paths.BuildsDir(), "canary")
}

// CanaryBinary is where a worker keeps a fetched staged build.
func CanaryBinary(version string) string {
	return filepath.Join(paths.CacheDir(), "canary", "takt-"+version+exeSuffix())
}

// ownBuild is the name the coordinator serves this OS and architecture's
// build under (GET /bin/<name>).
func ownBuild() string {
	return "takt-" + runtime.GOOS + "-" + runtime.GOARCH + exeSuffix()
}

// canaryExecutable is the binary a canary job's runner uses, or an error
// when the staged build isn't here (a canary must never fall back to live).
func canaryExecutable(version string) (string, error) {
	if !canaryVersion.MatchString(version) {
		return "", fmt.Errorf("bad canary version %q", version)
	}
	p := CanaryBinary(version)
	// Windows has no executable bit: a file that's there is runnable.
	if st, err := os.Stat(p); err != nil || (runtime.GOOS != "windows" && st.Mode()&0o111 == 0) {
		return "", fmt.Errorf("canary build %s isn't on this machine", version)
	}
	return p, nil
}

// FetchCanary puts the staged build of version in this machine's cache:
// copied from the staging folder on the coordinator's own machine,
// downloaded over the link everywhere else. It checks the build says it is
// that version before keeping it.
func FetchCanary(version string) error {
	if !canaryVersion.MatchString(version) {
		return fmt.Errorf("bad canary version %q", version)
	}
	dst := CanaryBinary(version)
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if selfupdate.Off() {
		return fmt.Errorf("canary build %s: %w", version, selfupdate.ErrOff)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// Several canary jobs on one machine fetch at once: each writes its own
	// temporary file, and whichever finishes first puts the build in place.
	f, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
	name := ownBuild()
	if src, err := os.Open(filepath.Join(CanaryStagingDir(), name)); err == nil {
		err = writeExecutable(tmp, src)
		src.Close()
		if err != nil {
			return err
		}
	} else {
		cfg, err := loadLinkConfig()
		if err != nil {
			return err
		}
		client := &http.Client{Timeout: 3 * time.Minute, Transport: link.PinnedTransport(cfg.Pin)}
		resp, err := getFromCoordinator(context.Background(), client, cfg, "/bin/canary/"+name)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("coordinator has no staged %s: %s", name, resp.Status)
		}
		if got := resp.Header.Get("X-Takt-Canary-Version"); got != version {
			return fmt.Errorf("coordinator staged %q, not %q", got, version)
		}
		if err := writeExecutable(tmp, resp.Body); err != nil {
			return err
		}
	}
	// Running a file just written can briefly fail with "text file busy":
	// a process forked at that moment may still hold it open for writing.
	var out []byte
	for try := 0; ; try++ {
		out, err = exec.Command(tmp, "version").Output()
		if err == nil || !errors.Is(err, syscall.ETXTBSY) || try == 20 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil || strings.TrimSpace(string(out)) != version {
		_ = os.Remove(tmp)
		return fmt.Errorf("staged build says %q, not %q", strings.TrimSpace(string(out)), version)
	}
	if err := os.Rename(tmp, dst); err != nil {
		if _, serr := os.Stat(dst); serr == nil {
			return nil // another job put the same build in place first
		}
		return err
	}
	return nil
}

func writeExecutable(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, 0o755) // a file made by os.CreateTemp starts at 0600
}

// exeSuffix is ".exe" on Windows, where a binary needs it to run.
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}
