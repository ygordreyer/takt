package worker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/selfupdate"
)

// A worker whose updates are off asks its coordinator for the version and
// nothing else, keeps its program, and says what differs.
func TestWorkerWithUpdatesOffOnlyReportsTheMismatch(t *testing.T) {
	t.Setenv(selfupdate.OffEnv, "1")
	old := model.BuildVersion
	t.Cleanup(func() { model.BuildVersion = old; noteUpdate("", "", "") })
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		_, _ = w.Write([]byte("1.3.0"))
	}))
	defer srv.Close()
	exe := filepath.Join(t.TempDir(), "takt")
	if err := os.WriteFile(exe, []byte("mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, current := range []string{"1.2.0", "1.2.0+abcdef0", "dev"} {
		model.BuildVersion, asked = current, nil
		if selfUpdate(context.Background(), link.WorkerConfig{URL: srv.URL}, exe, true) {
			t.Fatalf("%s: asked for a restart", current)
		}
		if len(asked) != 1 || asked[0] != "/version" {
			t.Fatalf("%s: asked the coordinator for %v", current, asked)
		}
		if b, _ := os.ReadFile(exe); string(b) != "mine" {
			t.Fatalf("%s: the program was replaced", current)
		}
		var m model.Machine
		addUpdateStatus(&m)
		if len(m.Readiness) != 1 || !strings.Contains(m.Readiness[0].Detail, "version mismatch: this machine runs takt "+current+", the coordinator runs 1.3.0") {
			t.Fatalf("%s: status says %+v", current, m.Readiness)
		}
	}
	model.BuildVersion = "1.3.0"
	selfUpdate(context.Background(), link.WorkerConfig{URL: srv.URL}, exe, false)
	var m model.Machine
	addUpdateStatus(&m)
	if len(m.Readiness) != 0 {
		t.Fatalf("the same version still has a note: %+v", m.Readiness)
	}
}

func TestUpdatesOffFetchNoOtherBuild(t *testing.T) {
	t.Setenv(selfupdate.OffEnv, "1")
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	if err := FetchCanary("1.3.0"); !errors.Is(err, selfupdate.ErrOff) {
		t.Fatalf("canary: %v", err)
	}
	get := func(context.Context, string) (*http.Response, error) {
		t.Fatal("downloaded a build for the VM")
		return nil, nil
	}
	if _, err := stageVMBuild(context.Background(), get, t.TempDir(), "arm64", "1.3.0", false); !errors.Is(err, selfupdate.ErrOff) {
		t.Fatalf("VM build: %v", err)
	}
}
