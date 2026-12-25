//go:build !windows

package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTreeOf(t *testing.T) {
	procs := map[int]procInfo{}
	for _, p := range []procInfo{
		{pid: 100, ppid: 1, pgid: 100, start: "a"},   // the runner
		{pid: 101, ppid: 100, pgid: 101, start: "a"}, // the job
		{pid: 102, ppid: 101, pgid: 101, start: "a"},
		{pid: 103, ppid: 1, pgid: 101, start: "a"}, // its parent ended, the group stayed
		{pid: 104, ppid: 1, pgid: 104, start: "a"}, // seen before it left the tree
		{pid: 105, ppid: 104, pgid: 104, start: "b"},
		{pid: 106, ppid: 1, pgid: 106, start: "c"}, // the number of one seen before
		{pid: 107, ppid: 1, pgid: 90, start: "a"},  // of a group whose leader ended
		{pid: 108, ppid: 1, pgid: 108, start: "a"}, // someone else's
	} {
		procs[p.pid] = p
	}
	known := map[int]treeProc{104: {104, "a"}, 106: {106, "a"}, 90: {90, "a"}, 91: {90, "a"}}
	got := map[int]bool{}
	for _, p := range treeOf(procs, known, 100) {
		got[p.pid] = true
	}
	for pid, want := range map[int]bool{100: false, 101: true, 102: true, 103: true, 104: true, 105: true, 106: false, 107: true, 108: false} {
		if got[pid] != want {
			t.Errorf("%d in the tree: %v", pid, got[pid])
		}
	}
}

// A daemon that left the job's session, group and parent keeps the attempt
// from being gone until it is stopped.
func TestADaemonLeftBehindIsNotGone(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("needs perl")
	}
	dir := launchDir(t, "seat1")
	if err := createOnce(dir, launchFile, launchStarted); err != nil {
		t.Fatal(err)
	}
	if err := startTree(dir); err != nil {
		t.Fatal(err)
	}
	if what := attemptLeft(dir, "seat1", 0); what != "" {
		t.Fatalf("nothing ran, and it still has %s", what)
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command("perl", "-e", `use POSIX; exit if fork; POSIX::setsid(); exit if fork; $SIG{TERM}="IGNORE"; open F, ">$ARGV[0].n"; print F $$; close F; rename "$ARGV[0].n", $ARGV[0]; sleep 60`, pidFile)
	cmd.Env = append(os.Environ(), attemptEnv("seat1", 0))
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	var pid int
	for range 100 {
		if raw, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(string(raw))
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	if what := attemptLeft(dir, "seat1", 0); !strings.Contains(what, "1 of its processes") {
		t.Fatalf("with the daemon there it says %q", what)
	}
	res, err := AttemptGone("seat1", 0)
	if err != nil || !res.Gone {
		t.Fatalf("%+v %v", res, err)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatal("gone, and the daemon still runs")
	}
}

func TestGoneNeedsProof(t *testing.T) {
	dir := launchDir(t, "seat2")
	if err := createOnce(dir, launchFile, launchStarted); err != nil {
		t.Fatal(err)
	}
	ask := func() GoneResult {
		t.Helper()
		out, err := Calls("m")["gone"](context.Background(), []string{"seat2", "0"}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out.(GoneResult)
	}
	if res := ask(); res.Gone {
		t.Fatal("gone, with no record of what ran")
	}
	if err := os.WriteFile(filepath.Join(dir, treeFile), []byte("boot another-boot\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := ask(); !res.Gone && bootID() != "" {
		t.Fatalf("the machine restarted, and it still has %s", res.Left)
	}
}

func TestAnAttemptThatNeverLaunchedIsGoneForGood(t *testing.T) {
	launchDir(t, "other")
	if res, err := AttemptGone("seat3", 0); err != nil || !res.Gone || res.Known {
		t.Fatalf("%+v %v", res, err)
	}
	if err := StartDetached(ExecRequest{JobID: "seat3"}); err == nil {
		t.Fatal("its start was taken afterwards")
	}
}
