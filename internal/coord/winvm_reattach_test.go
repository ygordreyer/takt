package coord

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// restartWithVMJob leaves, in a state directory, what a coordinator that
// stopped while j ran on its Windows VM's worker leaves: the running job
// on its host, the VM's token (marked started when started is set) and its
// worker's machine record. It returns the restarted coordinator, the VM
// worker's token, and the job.
func restartWithVMJob(t *testing.T, started bool) (*Coordinator, string, model.Job) {
	t.Helper()
	t.Setenv("TAKT_WINDOWS_VMS", "off")
	dir := t.TempDir()
	c1, err := New(Config{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	on := true
	_ = c1.store.UpsertMachine(model.Machine{Name: "workstation", Coordinator: true, Online: true, OS: "linux", WindowsVMs: &on})
	j := winJob("20261201-010502-fc078545", 0, "workstation")
	j.LogPath = filepath.Join(dir, "job.log")
	_ = os.WriteFile(j.LogPath, []byte("takt: the Windows VM on workstation is up\n"), 0o600)
	if err := c1.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	name := winVMMachine(j)
	tok, err := c1.tokens.mintFor(name, j.ID, "workstation")
	if err != nil {
		t.Fatal(err)
	}
	if started {
		c1.tokens.markStarted(name)
	}
	_ = c1.store.UpsertMachine(model.Machine{Name: name, Online: true, OS: "windows", EphemeralJob: j.ID})
	c1.Close()

	c2, err := New(Config{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c2.Close)
	return c2, tok, j
}

func waitJob(t *testing.T, c *Coordinator, id string, ok func(model.Job) bool) model.Job {
	t.Helper()
	var got model.Job
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, _, _ = c.store.GetJob(id)
		if ok(got) {
			return got
		}
	}
	t.Fatalf("job never got there: %+v", got)
	return got
}

// After a coordinator restart, a job running on its Windows VM's worker
// carries on: the worker dials in again with its token, the coordinator
// attaches to the job there from where the log left off, and the job ends
// as it would have, on the same attempt; only then does the VM go.
func TestCoordinatorRestartReattachesToWindowsVMJob(t *testing.T) {
	c, tok, j := restartWithVMJob(t, true)
	var stops vmStops
	c.stopWinVMFn = stops.stop
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.ServeLink(ctx, "127.0.0.1:0") }()
	port := ""
	for i := 0; port == "" && i < 400; i++ {
		time.Sleep(5 * time.Millisecond)
		c.mu.Lock()
		port = c.linkPort
		c.mu.Unlock()
	}
	if port == "" {
		t.Fatal("the link port never came up")
	}
	c.reattachRunningJobs("")
	c.reconcileWindowsVMs() // as at start: the attempt is current, so its VM stays
	if len(stops.list()) != 0 {
		t.Fatalf("destroyed %v before the job ended", stops.list())
	}

	// The VM's worker: it answers attach with the rest of the job's output.
	var mu sync.Mutex
	var attached [][]string
	handler := link.Handler(map[string]link.Command{
		"attach": func(_ context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
			mu.Lock()
			attached = append(attached, append([]string{"attach"}, args...))
			mu.Unlock()
			fmt.Fprintln(out, "output from the VM after the restart")
			return worker.ExecResult{}, nil
		},
	})
	name := winVMMachine(j)
	cfg := link.WorkerConfig{URL: "https://127.0.0.1:" + port, Token: tok, Pin: c.linkPin, Name: name}
	go func() {
		_ = link.Serve(ctx, cfg, link.Hello{Machine: name, OS: "windows", Arch: "amd64", Version: "test"}, handler, func(string, ...any) {})
	}()

	got := waitJob(t, c, j.ID, func(j model.Job) bool { return j.State.Terminal() })
	if got.State != model.StateDone || got.Attempt() != 0 || got.Machine != "workstation" {
		t.Fatalf("job %+v", got)
	}
	mu.Lock()
	if len(attached) != 1 || attached[0][1] != j.ID || attached[0][2] != "0" || attached[0][3] != "0" { // the log has only a note yet
		t.Fatalf("attached %v", attached)
	}
	mu.Unlock()
	if log, _ := os.ReadFile(j.LogPath); !strings.Contains(string(log), "output from the VM after the restart") || strings.Contains(string(log), "went back to the queue") {
		t.Fatalf("job log: %q", log)
	}
	for deadline := time.Now().Add(5 * time.Second); len(stops.list()) == 0 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if want := []string{"workstation " + j.ID + " r0"}; fmt.Sprint(stops.list()) != fmt.Sprint(want) {
		t.Fatalf("destroyed %v, want %v", stops.list(), want)
	}
	if _, ok, _ := c.store.GetMachine(name); ok {
		t.Fatal("the VM's worker is still a machine after its job ended")
	}
}

// A VM whose worker doesn't come back within the reattach wait is lost:
// destroyed, and the job goes back to the queue with no retry counted.
func TestWindowsVMWorkerThatDoesNotReturnIsLost(t *testing.T) {
	old := LinkReattachWait
	LinkReattachWait = 200 * time.Millisecond
	defer func() { LinkReattachWait = old }()
	c, _, j := restartWithVMJob(t, true)
	var stops vmStops
	c.stopWinVMFn = stops.stop
	c.reattachRunningJobs("")
	got := waitJob(t, c, j.ID, func(j model.Job) bool { return j.State == model.StateQueued })
	if got.Attempt() != 1 || got.Retries != 0 {
		t.Fatalf("job %+v", got)
	}
	if want := []string{"workstation " + j.ID + " r0"}; fmt.Sprint(stops.list()) != fmt.Sprint(want) {
		t.Fatalf("destroyed %v, want %v", stops.list(), want)
	}
	if _, ok, _ := c.store.GetMachine(winVMMachine(j)); ok {
		t.Fatal("the lost VM's worker is still a machine")
	}
}
