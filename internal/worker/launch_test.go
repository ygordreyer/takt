package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func launchDir(t *testing.T, job string) string {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(k, home)
	}
	dir := JobRuntimeDir(job, 0)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "req.json"), []byte(`{"job_id":"`+job+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestARevokedAttemptNeverLaunches(t *testing.T) {
	dir := launchDir(t, "j1")
	for range 2 { // asked twice, it answers the same
		if res, err := Revoke("j1", 0); err != nil || res.Started || !res.Known {
			t.Fatalf("revoke: %+v %v", res, err)
		}
	}
	req := ExecRequest{JobID: "j1", gate: &launchGate{dir: dir}}
	if err := req.launch(context.Background()); err == nil {
		t.Fatal("a revoked attempt launched")
	}
	if err := StartDetached(ExecRequest{JobID: "j1"}); err == nil {
		t.Fatal("a start that came after the revoke was taken")
	}
}

func TestALaunchedAttemptCantBeRevoked(t *testing.T) {
	dir := launchDir(t, "j2")
	req := ExecRequest{JobID: "j2", gate: &launchGate{dir: dir}}
	for range 2 { // each step of the same runner asks
		if err := req.launch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := Revoke("j2", 0); err != nil || !res.Started {
		t.Fatalf("revoke: %+v %v", res, err)
	}
	other := ExecRequest{JobID: "j2", gate: &launchGate{dir: dir}}
	if err := other.launch(context.Background()); err == nil {
		t.Fatal("a second runner launched the same attempt")
	}
}

func TestRevokeBeforeTheStartArrives(t *testing.T) {
	launchDir(t, "other")
	if res, err := Revoke("j3", 1); err != nil || res.Started || res.Known {
		t.Fatalf("revoke: %+v %v", res, err)
	}
	if err := StartDetached(ExecRequest{JobID: "j3", Attempt: 1}); err == nil {
		t.Fatal("the late start was taken")
	}
}

// A marker cut short by a crash says nothing for sure: it counts as started.
func TestAHalfWrittenMarkerCountsAsStarted(t *testing.T) {
	dir := launchDir(t, "j4")
	if err := os.WriteFile(filepath.Join(dir, launchFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := Revoke("j4", 0); err != nil || !res.Started {
		t.Fatalf("revoke: %+v %v", res, err)
	}
}
