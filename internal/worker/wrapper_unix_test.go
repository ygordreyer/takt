//go:build !windows

package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/joblog"
)

// recordingWrapper writes the arguments it got to a file and becomes the
// command after them.
func recordingWrapper(t *testing.T) (setting, record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record")
	prog := filepath.Join(dir, "my wrap")
	script := "#!/bin/sh\necho \"tag=$1\" >> '" + record + "'\nshift\necho \"command=$1\" >> '" + record + "'\nexec \"$@\"\n"
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return "'" + prog + "' tag", record
}

func TestAJobStartsThroughItsWrapper(t *testing.T) {
	stubScopes(t, false)
	setting, record := recordingWrapper(t)
	t.Setenv(JobWrapperEnv, setting)
	var out bytes.Buffer
	res := RunExec(t.Context(), ExecRequest{
		JobID: "j", WorkDir: t.TempDir(), PrepareCmd: "echo prepared",
		Command: `echo "it's $HOME" "[$` + JobWrapperEnv + `]"; exit 7`,
	}, &out)
	if res.ExitCode != 7 || res.InfraError != "" {
		t.Fatalf("%+v\n%s", res, out.String())
	}
	var own, notes bytes.Buffer
	_ = joblog.Split(out.String(), &own, &notes)
	if want := "it's " + os.Getenv("HOME") + " []\n"; own.String() != want || notes.String() != "takt: preparing: echo prepared\nprepared\n" {
		t.Fatalf("output %q, want %q; notes %q", own.String(), want, notes.String())
	}
	if b, _ := os.ReadFile(record); !strings.HasPrefix(string(b), "tag=tag\ncommand=") || strings.Count(string(b), "tag=") != 1 {
		t.Fatalf("the wrapper got %q", b)
	}
}

func TestAStopReachesTheJobThroughItsWrapper(t *testing.T) {
	stubScopes(t, false)
	setting, _ := recordingWrapper(t)
	t.Setenv(JobWrapperEnv, setting)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan ExecResult, 1)
	go func() {
		done <- RunExec(ctx, ExecRequest{JobID: "j", WorkDir: dir,
			Command: `trap 'echo bye > stopped; exit 0' TERM; echo $$ > pid; while :; do sleep 0.05; done`}, nil)
	}()
	pid := filepath.Join(dir, "pid")
	for i := 0; ; i++ {
		if b, _ := os.ReadFile(pid); len(b) > 0 {
			break
		}
		if i > 200 {
			t.Fatal("the job didn't start")
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	<-done
	if b, _ := os.ReadFile(filepath.Join(dir, "stopped")); string(b) != "bye\n" {
		t.Fatalf("the job didn't get the signal: %q", b)
	}
}

func TestTheWrapperIsInsideTheJobsScope(t *testing.T) {
	req := ExecRequest{Command: "true", Cores: 1, Interactive: true}
	req.wrapper = []string{"/opt/wrap", "tag"}
	line := strings.Join(scopeArgs(req, "u"), "\n")
	if !strings.Contains(line, "\n19\n/opt/wrap\ntag\nsh\n-c\n") {
		t.Fatalf("scope arguments: %q", line)
	}
}

func stubScopes(t *testing.T, on bool) {
	t.Helper()
	old := systemdScopes
	systemdScopes = func() bool { return on }
	t.Cleanup(func() { systemdScopes = old })
}
