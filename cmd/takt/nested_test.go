package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

// takt run inside a Takt job runs its command in that job, in the working
// directory, with its --env, and exits with its code, saying so on stderr.
func TestRunInsideAJobRunsInIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell")
	}
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	code := runInJob("20261202-000000-abc", `pwd; echo "$GREETING"; exit 3`, dir, []string{"GREETING=hello"}, 0, &out, &errOut)
	if code != 3 {
		t.Errorf("exit %d, want 3", code)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if got := out.String(); !strings.Contains(got, want) || !strings.Contains(got, "hello") {
		t.Errorf("output %q", got)
	}
	if !strings.Contains(errOut.String(), "inside Takt job 20261202-000000-abc, so this runs in that job") {
		t.Errorf("stderr %q", errOut.String())
	}
	if code := runInJob("x", "sleep 5", dir, nil, 1, &out, &errOut); code != 124 {
		t.Errorf("timeout: exit %d", code)
	}
}

// Only a request that asks for nothing the outer job may lack runs in it:
// xcodebuild with --feature darwin inside a Linux container job must go to
// a macOS VM as its own job.
func TestOnlyPlainRequestsRunInTheOuterJob(t *testing.T) {
	plain := model.Job{Command: "go test ./...", Env: []string{"A=1"}, TimeoutSec: 600}
	if !runsInOuterJob(plain, true) {
		t.Error("a plain blocking run runs in the outer job")
	}
	for name, j := range map[string]model.Job{
		"darwin":   {Command: "xcodebuild", Needs: model.Needs{Features: []string{"darwin"}}},
		"windows":  {Command: "cargo test", Needs: model.Needs{Features: []string{"windows"}}},
		"cuda":     {Command: "nvidia-smi", Needs: model.Needs{Features: []string{"cuda"}}},
		"browser":  {Command: "npx playwright test", Needs: model.Needs{Features: []string{"browser"}}},
		"gpu mem":  {Command: "python train.py", Needs: model.Needs{GPUMemMB: 8000}},
		"with":     {Command: "cargo build", WithDirs: []string{"../lib"}},
		"artifact": {Command: "make dist", Artifacts: []string{"dist/*"}},
		"here":     {Command: "bin/dev", Here: true},
		"machine":  {Command: "true", PinMachine: "box"},
		"label":    {Command: "true", Labels: []string{"work"}},
		"seat":     {Command: "true", Seats: map[string]int{"unity": 1}},
	} {
		if runsInOuterJob(j, true) {
			t.Errorf("%s runs in the outer job", name)
		}
	}
	if runsInOuterJob(plain, false) {
		t.Error("--detach runs in the outer job")
	}
}

// The whole command: takt run with TAKT_JOB_ID set never reaches a
// coordinator (there is none here), and runs the command in place.
func TestTaktRunInsideAJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell")
	}
	if os.Getenv("TAKT_TEST_MAIN") == "1" {
		os.Args = []string{"takt", "run", "--env", "X=1", "--", "echo nested-$X; exit 5"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTaktRunInsideAJob$")
	cmd.Env = append(os.Environ(), "TAKT_TEST_MAIN=1", "TAKT_JOB_ID=outer-job", "TAKT_STATE_DIR="+t.TempDir())
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	exit, _ := err.(*exec.ExitError)
	if exit == nil || exit.ExitCode() != 5 || !strings.Contains(out.String(), "nested-1") || !strings.Contains(errOut.String(), "inside Takt job outer-job") {
		t.Fatalf("err %v\nstdout %s\nstderr %s", err, out.String(), errOut.String())
	}
}
