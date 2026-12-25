package paths

import (
	"os"
	"path/filepath"
)

// StandaloneEnv is the one folder a standalone worker (takt worker
// standalone) keeps everything in: its config, state, cache and log. It
// wins over the other settings and over a system install, so nothing lands
// beside another Takt on the machine. The worker sets it for what it starts.
const StandaloneEnv = "TAKT_STANDALONE_DIR"

// Standalone is the standalone worker's folder, "" for any other Takt.
func Standalone() string { return standalone(os.Getenv) }

func standalone(getenv func(string) string) string {
	d := getenv(StandaloneEnv)
	if !filepath.IsAbs(d) {
		return ""
	}
	return filepath.Clean(d)
}

// UseStandalone has this process, and those it starts, keep everything in dir.
func UseStandalone(dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Setenv(StandaloneEnv, dir); err != nil {
		return err
	}
	ReloadSystem()
	return nil
}
