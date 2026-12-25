// Package paths says where Takt keeps its files on each OS.
//
// Two directories hold everything:
//
//   - The state directory holds what Takt can't rebuild: the coordinator's
//     database, job logs, tokens, keys and sealed secrets. TAKT_STATE_DIR
//     moves it.
//   - The cache directory holds everything Takt can rebuild: the image
//     registry, build caches, clones, job checkouts and VM images. It is
//     the big one, and TAKT_CACHE_DIR moves it, for example to a larger
//     disk. The worker's disk policy (worker/disk.go) removes what has
//     gone unused, and more when its disk has less than KeepFreePercent free.
//
// Defaults follow each OS's conventions:
//
//	          state                                 cache
//	Linux     $XDG_STATE_HOME/takt                  $XDG_CACHE_HOME/takt
//	          (~/.local/state/takt)                 (~/.cache/takt)
//	macOS     ~/Library/Application Support/takt    ~/Library/Caches/takt
//	Windows   %LOCALAPPDATA%\takt\state             %LOCALAPPDATA%\takt\cache
//
// A machine-level install (System, which the installer writes) moves both
// to system directories for every process on the machine: see SystemLayout.
//
// A machine that already has state in ~/.local/state/takt (where every OS
// kept it before) keeps using it, so nothing is lost on upgrade.
package paths

import (
	"os"
	"path/filepath"
	"runtime"
)

// KeepFreePercent is how much of each disk Takt writes to the worker keeps
// free (its cache directory's and Docker's), and the registry's too.
const KeepFreePercent = 15

// MinFreePercent: a worker whose disk has less than this free even after
// Takt removed what it could takes no new jobs until it has more, since a
// job filling the disk would take the machine down with it. Several builds
// started together can write 5% of a 500 GB disk before the next look.
const MinFreePercent = 10

// env is what the defaults read: the OS, the environment and the home
// directory. Tests give their own.
type env struct {
	goos   string
	getenv func(string) string
	home   string
	exists func(string) bool
	system func() (System, bool) // the machine's system install, if any
}

func osEnv() env {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.TempDir()
	}
	return env{goos: runtime.GOOS, getenv: os.Getenv, home: home, exists: isDir, system: SystemInstall}
}

func (e env) sys() (System, bool) {
	if e.system == nil {
		return System{}, false
	}
	return e.system()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// StateDir is where Takt keeps what it can't rebuild.
func StateDir() string { return stateDir(osEnv()) }

// CacheDir is where Takt keeps everything it can rebuild.
func CacheDir() string { return cacheDir(osEnv()) }

// DefaultCacheDir is the OS's cache directory for Takt, ignoring
// TAKT_CACHE_DIR: small per-machine files that must stay put when the big
// cache moves (running jobs' runtime files, probe results).
func DefaultCacheDir() string { return defaultCacheDir(osEnv()) }

func legacyStateDir(e env) string { return filepath.Join(e.home, ".local", "state", "takt") }

func stateDir(e env) string {
	if d := standalone(e.getenv); d != "" {
		return filepath.Join(d, "state")
	}
	if d := e.getenv("TAKT_STATE_DIR"); d != "" {
		return d
	}
	if s, ok := e.sys(); ok {
		return s.State
	}
	var dir string
	switch e.goos {
	case "darwin":
		dir = filepath.Join(e.home, "Library", "Application Support", "takt")
	case "windows":
		dir = filepath.Join(localAppData(e), "takt", "state")
	default:
		base := e.getenv("XDG_STATE_HOME")
		if !filepath.IsAbs(base) {
			base = filepath.Join(e.home, ".local", "state")
		}
		dir = filepath.Join(base, "takt")
	}
	// A machine set up before Takt used the OS's own state dir keeps its
	// old one: its worker key, tokens and database live there. Something
	// may create the new dir early (a cache or probe file), so its mere
	// existence must not switch an upgraded machine over; only a worker key
	// or database of its own does.
	if legacy := legacyStateDir(e); dir != legacy && e.exists(legacy) && !e.exists(filepath.Join(dir, "worker.key")) && !e.exists(filepath.Join(dir, "takt.db")) {
		return legacy
	}
	return dir
}

func cacheDir(e env) string {
	if d := standalone(e.getenv); d != "" {
		return filepath.Join(d, "cache")
	}
	if d := e.getenv("TAKT_CACHE_DIR"); d != "" {
		return d
	}
	return defaultCacheDir(e)
}

func defaultCacheDir(e env) string {
	if d := standalone(e.getenv); d != "" {
		return filepath.Join(d, "cache")
	}
	if s, ok := e.sys(); ok {
		return s.Cache
	}
	switch e.goos {
	case "darwin":
		return filepath.Join(e.home, "Library", "Caches", "takt")
	case "windows":
		return filepath.Join(localAppData(e), "takt", "cache")
	default:
		base := e.getenv("XDG_CACHE_HOME")
		if !filepath.IsAbs(base) {
			base = filepath.Join(e.home, ".cache")
		}
		return filepath.Join(base, "takt")
	}
}

func localAppData(e env) string {
	if d := e.getenv("LOCALAPPDATA"); d != "" {
		return d
	}
	return filepath.Join(e.home, "AppData", "Local")
}

// Overrides are Takt's own settings set in this process's environment,
// as NAME=VALUE, for processes that don't inherit it: a transient systemd
// unit starts from the user manager's environment, not ours.
func Overrides() []string {
	var out []string
	for _, k := range []string{"TAKT_STATE_DIR", "TAKT_CACHE_DIR", systemMarkerEnv, "TAKT_NO_SELF_UPDATE", StandaloneEnv} {
		if v := os.Getenv(k); v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}
