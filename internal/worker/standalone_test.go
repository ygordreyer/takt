package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/paths"
)

func standaloneDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "w")
	t.Setenv(paths.StandaloneEnv, dir)
	paths.ReloadSystem()
	t.Cleanup(paths.ReloadSystem)
	return dir
}

func TestStandaloneSetsNothingUpOnTheMachine(t *testing.T) {
	dir := standaloneDir(t)
	if got := linkConfigPath(); got != filepath.Join(dir, "worker.json") {
		t.Fatalf("its config is in %s", got)
	}
	if hasSystemdUser() || systemShuttingDown() {
		t.Fatal("it uses the machine's service manager")
	}
	on := true
	ApplyCapabilities(Capabilities{WindowsVMs: &on, MacOSVMs: &on, LinuxVM: &on})
	if linuxVMOn() || macOSVMsWanted() || windowsVMsWanted() {
		t.Fatal("the coordinator turned a VM on")
	}
	if runtime.GOOS == "darwin" && os.Geteuid() != 0 && !slices.Contains(probeFeatures(), "macos-native") {
		t.Fatal("native macOS jobs are off")
	}
}

func TestStandaloneRefusesWhatItCantRun(t *testing.T) {
	dir := standaloneDir(t)
	if code := runStandalone(nil); code != 2 {
		t.Fatalf("no folder: %d", code)
	}
	if runtime.GOOS == "windows" {
		return // go test has no console there, and it would start a takt.exe
	}
	t.Setenv("TAKT_NO_SELF_UPDATE", "")
	if code := runStandalone([]string{"--dir", dir}); code != 1 {
		t.Fatalf("a first run without a join line: %d", code)
	}
	unlock, ok := filelock.TryLock(filepath.Join(dir, "worker.lock"))
	if !ok {
		t.Fatal("the refused run kept the folder's lock")
	}
	defer unlock()
	if code := runStandalone([]string{"--dir", dir, "--url", "https://127.0.0.1:1", "--pin", "x", "--token", "y"}); code != 1 {
		t.Fatalf("a second worker in the folder: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "worker.json")); err == nil {
		t.Fatal("the second worker wrote the first one's config")
	}
}

func TestWorkerURLs(t *testing.T) {
	cfg := link.WorkerConfig{URL: "https://a", URLs: workerURLs("https://a", " https://b, https://c,https://b")}
	if want := []string{"https://a", "https://b", "https://c"}; !slices.Equal(cfg.URLs, want) {
		raw, _ := json.Marshal(cfg)
		t.Fatalf("%s", raw)
	}
	if got := workerURLs("https://a", ""); got != nil {
		t.Fatalf("no --urls: %v", got)
	}
}
