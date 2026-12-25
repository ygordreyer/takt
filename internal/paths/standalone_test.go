package paths

import (
	"path/filepath"
	"testing"
)

func TestStandaloneKeepsEverythingInItsFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "worker")
	t.Setenv(StandaloneEnv, "")
	t.Setenv("TAKT_STATE_DIR", "/elsewhere/state")
	t.Setenv("TAKT_CACHE_DIR", "/elsewhere/cache")
	if Standalone() != "" || StateDir() != "/elsewhere/state" {
		t.Fatal("standalone without its setting")
	}
	if err := UseStandalone(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ReloadSystem)
	for got, want := range map[string]string{
		StateDir(): filepath.Join(dir, "state"), CacheDir(): filepath.Join(dir, "cache"), DefaultCacheDir(): filepath.Join(dir, "cache"),
	} {
		if got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
	if _, ok := SystemInstall(); ok {
		t.Error("sees a system install")
	}
}
