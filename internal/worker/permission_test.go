package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A start that asks waits for its permission, and the phases say where it is.
func TestAStartWaitsForItsPermission(t *testing.T) {
	dir := launchDir(t, "p1")
	phase := func(seen string) string { return startPhase(context.Background(), "p1", 0, seen).Phase }
	if p := phase("x"); p != StartSent {
		t.Fatalf("before anything: %q", p)
	}
	req := ExecRequest{JobID: "p1", gate: &launchGate{dir: dir, asks: true}}
	done := make(chan error, 1)
	go func() { done <- req.launch(context.Background()) }()
	for p := phase(StartSent); p != StartAsking; p = phase(p) {
	}
	select {
	case err := <-done:
		t.Fatalf("it went on without permission: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	for range 2 { // said twice
		if err := permitStart("p1", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p := phase(StartAsking); p != StartStarted {
		t.Fatalf("afterwards: %q", p)
	}
}

// What was taken back stays so, whatever is permitted later.
func TestAPermissionAfterTheAttemptWasTakenBack(t *testing.T) {
	dir := launchDir(t, "p2")
	if res, err := Revoke("p2", 0); err != nil || res.Started {
		t.Fatalf("%+v %v", res, err)
	}
	if err := permitStart("p2", 0); err != nil {
		t.Fatal(err)
	}
	req := ExecRequest{JobID: "p2", gate: &launchGate{dir: dir, asks: true}}
	if err := req.launch(context.Background()); err == nil {
		t.Fatal("it started")
	}
	if p := startPhase(context.Background(), "p2", 0, "").Phase; p != StartVoid {
		t.Fatalf("phase %q", p)
	}
}

// A coordinator that never comes back doesn't leave a start waiting for
// good, and the one that comes back later may run the job again.
func TestAStartGivesUp(t *testing.T) {
	dir := launchDir(t, "p3")
	old := startWaitMax
	startWaitMax = 50 * time.Millisecond
	defer func() { startWaitMax = old }()
	req := ExecRequest{JobID: "p3", gate: &launchGate{dir: dir, asks: true}}
	if err := req.launch(context.Background()); err == nil {
		t.Fatal("it started")
	}
	if res, err := Revoke("p3", 0); err != nil || res.Started {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestAnOrphanedStartRunsNothing(t *testing.T) {
	dir := launchDir(t, "p4")
	if err := permitStart("p4", 0); err != nil {
		t.Fatal(err)
	}
	g := launchGate{dir: dir, asks: true}
	if err := g.await(context.Background(), func() bool { return true }); err == nil {
		t.Fatal("it went on without its runner")
	}
}

func TestAMissingProgramUsesUpTheAttempt(t *testing.T) {
	dir := launchDir(t, "p5")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "here.exe"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "here"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + bin}
	req := ExecRequest{JobID: "p5", SnapshotRef: "x", Command: "not-here -v", gate: &launchGate{dir: dir, asks: true}}
	if name := req.missingProgram(dir, env, windowsHost); name != "not-here" {
		t.Fatalf("missing %q", name)
	}
	for command, r := range map[string]ExecRequest{
		"here -v":            {SnapshotRef: "x"},
		"$TOOL -v":           {SnapshotRef: "x"},
		"not-here || true":   {SnapshotRef: "x"},
		"not-here -v":        {},                                     // in a person's folder
		"not-here --version": {SnapshotRef: "x", PrepareCmd: "here"}, // prepare may bring it
	} {
		r.Command, r.gate = command, req.gate
		if name := r.missingProgram(dir, env, windowsHost); name != "" {
			t.Errorf("%q: %q counts as missing", command, name)
		}
	}
	res := req.withoutProgram("not-here", nil)
	if res.MissingProgram != "not-here" || res.ToolHere || !IsLaunchVoid(res.InfraError) {
		t.Fatalf("%+v", res)
	}
	if err := permitStart("p5", 0); err != nil {
		t.Fatal(err)
	}
	if err := req.launch(context.Background()); err == nil {
		t.Fatal("it started after that")
	}
}

// The answer is yes or no, for names only: never for a path.
func TestToolsAnswerYesOrNo(t *testing.T) {
	got := askTools([]string{"go", "surely-not-a-program", "../go", "/bin/sh"})
	if !got["go"] || got["surely-not-a-program"] || len(got) != 2 {
		t.Fatalf("%v", got)
	}
	if again := toolsHere(); len(again) < 2 || !again["go"] {
		t.Fatalf("a probe says %v", again)
	}
}
