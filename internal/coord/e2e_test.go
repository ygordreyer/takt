package coord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/secrets"
)

func TestEndToEndTwoMachinesDedupeFailFastAndInfraRetry(t *testing.T) {
	hostJobs(t)
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	// Two machines whose workers run their jobs here.
	linkWorker(t, c, "worker-a", false)
	linkWorker(t, c, "worker-b", false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.ServeUnix(ctx) }()
	time.Sleep(100 * time.Millisecond)

	client := NewClient(stateDir)

	// 1. Submit two identical jobs concurrently (with exact GitCommit) -> second attaches via in-flight dedupe.
	j1, err := client.Submit(ctx, model.Job{
		Command:   "sleep 0.4 && echo hello-takt",
		GitCommit: "commit-aaa111",
		Kind:      "echo-test",
		Priority:  model.PriorityCheck,
		Needs:     model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatalf("submit j1: %v", err)
	}
	j2, err := client.Submit(ctx, model.Job{
		Command:   "sleep 0.4 && echo hello-takt",
		GitCommit: "commit-aaa111",
		Kind:      "echo-test",
		Priority:  model.PriorityCheck,
		Needs:     model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatalf("submit j2: %v", err)
	}
	if j2.AttachedTo != j1.ID {
		t.Fatalf("expected j2 to attach to j1 (%s), got AttachedTo=%q", j1.ID, j2.AttachedTo)
	}

	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()
	d1, err := client.Wait(wctx, j1.ID)
	if err != nil || d1.State != model.StateDone {
		t.Fatalf("j1 did not finish done: err=%v job=%+v", err, d1)
	}
	d2, err := client.Wait(wctx, j2.ID)
	if err != nil || d2.State != model.StateDone {
		t.Fatalf("j2 did not finish done: err=%v job=%+v", err, d2)
	}
	// It ran as j1 did, so it reports j1's run, not 292 years.
	if !d2.StartedAt.Equal(d1.StartedAt) || d2.EndedAt.Sub(d2.StartedAt) > time.Minute {
		t.Fatalf("attached job's run: started %v, ended %v (j1 started %v)", d2.StartedAt, d2.EndedAt, d1.StartedAt)
	}

	// 2. The same job after the first finished runs again: Takt keeps no cache of passes.
	j3, err := client.Submit(ctx, model.Job{
		Command:   "sleep 0.4 && echo hello-takt",
		GitCommit: "commit-aaa111",
		Kind:      "echo-test",
		Priority:  model.PriorityCheck,
		Needs:     model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil || j3.AttachedTo != "" || j3.State != model.StateQueued {
		t.Fatalf("expected a fresh queued run, got err=%v job=%+v", err, j3)
	}
	if d3, err := client.Wait(wctx, j3.ID); err != nil || d3.State != model.StateDone {
		t.Fatalf("j3 did not finish done: err=%v job=%+v", err, d3)
	}

	// 3. Group fail-fast: slow sibling is cancelled when fast sibling fails.
	slow, err := client.Submit(ctx, model.Job{
		Command:  "sleep 20",
		Kind:     "slow-half",
		GroupID:  "grp-1",
		Priority: model.PriorityCheck,
		Needs:    model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	fastFail, err := client.Submit(ctx, model.Job{
		Command:  "sleep 0.2 && exit 1",
		Kind:     "fast-half",
		GroupID:  "grp-1",
		Priority: model.PriorityCheck,
		Needs:    model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Wait(wctx, fastFail.ID); err != nil {
		t.Fatal(err)
	}
	slowDone, err := client.Wait(wctx, slow.ID)
	if err != nil || slowDone.State != model.StateCancelled {
		t.Fatalf("expected slow sibling cancelled by fail-fast, got err=%v state=%s", err, slowDone.State)
	}

	// 4. Infrastructure failure (exit 143, ended by a signal) retries
	// automatically on a different machine.
	marker := filepath.Join(t.TempDir(), "once")
	retryJob, err := client.Submit(ctx, model.Job{
		Command:  "if [ ! -f " + marker + " ]; then touch " + marker + "; exit 143; fi; echo ok",
		Kind:     "infra-retry-test",
		Priority: model.PriorityCheck,
		Needs:    model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	retried, err := client.Wait(wctx, retryJob.ID)
	if err != nil || retried.State != model.StateDone || retried.Retries != 1 {
		t.Fatalf("expected infra retry to succeed with retries=1, got err=%v job=%+v", err, retried)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("marker missing: %v", err)
	}
}

func TestSealedSecretsNeverInDBLogsOrStatus(t *testing.T) {
	hostJobs(t)
	stateDir := socketDir(t)
	t.Setenv("TAKT_STATE_DIR", stateDir)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	linkWorker(t, c, "workstation", true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.ServeUnix(ctx) }()
	time.Sleep(100 * time.Millisecond)

	client := NewClient(stateDir)
	machines, err := client.Machines(ctx)
	if err != nil || len(machines) == 0 || machines[0].PubKey == "" {
		t.Fatalf("expected local machine with PubKey, got %+v err=%v", machines, err)
	}

	const secretVal = "ultra-secret-master-key-987654"
	ct, err := secrets.Seal(machines[0].PubKey, map[string]string{"RAILS_MASTER_KEY": secretVal})
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// Job receives RAILS_MASTER_KEY in process env and intentionally echoes it to test redaction.
	j, err := client.Submit(ctx, model.Job{
		Command:       `test -n "$RAILS_MASTER_KEY" && echo "GOT_LEN=$(printf %s "$RAILS_MASTER_KEY" | wc -c | tr -d ' ') LEAK=$RAILS_MASTER_KEY"`,
		Kind:          "secret-check",
		Priority:      model.PriorityCheck,
		SecretNames:   []string{"RAILS_MASTER_KEY"},
		SealedSecrets: map[string]string{machines[0].Name: ct},
		Here:          true, Needs: model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()
	done, err := client.Wait(wctx, j.ID)
	if err != nil || done.State != model.StateDone || done.ExitCode != 0 {
		t.Fatalf("secret job failed: err=%v job=%+v", err, done)
	}

	// 1. Logs must prove env var was received (len 30) AND secret value was redacted.
	logs, err := client.Logs(ctx, j.ID)
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if !strings.Contains(logs, "GOT_LEN=30") {
		t.Fatalf("expected secret in job env, got logs: %q", logs)
	}
	if strings.Contains(logs, secretVal) || !strings.Contains(logs, "[REDACTED]") {
		t.Fatalf("secret value leaked in logs or was not redacted: %q", logs)
	}

	// 2. SQLite database must contain neither plaintext nor ciphertext.
	dbBytes, err := os.ReadFile(filepath.Join(stateDir, "takt.db"))
	if err != nil {
		t.Fatalf("read db: %v", err)
	}
	if strings.Contains(string(dbBytes), secretVal) || strings.Contains(string(dbBytes), ct) {
		t.Fatalf("secret plaintext or ciphertext found in SQLite database")
	}

	// 3. Status JSON must not contain plaintext or ciphertext.
	st, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	stJSON, _ := json.Marshal(st)
	if strings.Contains(string(stJSON), secretVal) || strings.Contains(string(stJSON), ct) {
		t.Fatalf("secret leaked in status JSON")
	}

	// 4. A job without sealed secrets gets nothing.
	jNoSec, err := client.Submit(ctx, model.Job{
		Command:  `test -z "$RAILS_MASTER_KEY" && echo NO_SECRET_OK`,
		Kind:     "no-secret-check",
		Priority: model.PriorityCheck,
		Here:     true, Needs: model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatalf("submit no-sec: %v", err)
	}
	doneNoSec, err := client.Wait(wctx, jNoSec.ID)
	if err != nil || doneNoSec.State != model.StateDone || doneNoSec.ExitCode != 0 {
		t.Fatalf("expected job without declaration to receive no secret: err=%v job=%+v", err, doneNoSec)
	}
}

func TestEnvForwardingAndDedupeIsolation(t *testing.T) {
	hostJobs(t)
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	linkWorker(t, c, "workstation", true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.ServeUnix(ctx) }()
	time.Sleep(100 * time.Millisecond)

	client := NewClient(stateDir)
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()

	j1, err := client.Submit(ctx, model.Job{
		Command:  `echo "DB=$TEST_DATABASE"`,
		Kind:     "env-test",
		Env:      []string{"TEST_DATABASE=cww_test_branch_a"},
		Priority: model.PriorityCheck,
		Here:     true, Needs: model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	d1, err := client.Wait(wctx, j1.ID)
	if err != nil || d1.State != model.StateDone {
		t.Fatalf("j1 failed: %v %+v", err, d1)
	}
	logs1, _ := client.Logs(ctx, j1.ID)
	if !strings.Contains(logs1, "DB=cww_test_branch_a") {
		t.Fatalf("expected DB=cww_test_branch_a, got %q", logs1)
	}

	// Same command, different --env: runs on its own with its own environment.
	j2, err := client.Submit(ctx, model.Job{
		Command:  `echo "DB=$TEST_DATABASE"`,
		Kind:     "env-test",
		Env:      []string{"TEST_DATABASE=cww_test_branch_b"},
		Priority: model.PriorityCheck,
		Here:     true, Needs: model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := client.Wait(wctx, j2.ID)
	if err != nil || d2.State != model.StateDone {
		t.Fatalf("j2 failed: %v %+v", err, d2)
	}
	logs2, _ := client.Logs(ctx, j2.ID)
	if !strings.Contains(logs2, "DB=cww_test_branch_b") {
		t.Fatalf("expected DB=cww_test_branch_b, got %q", logs2)
	}
}

func TestWebDashboardAndSSE(t *testing.T) {
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	linkWorker(t, c, "workstation", true)

	ts := httptest.NewServer(c.WebHandler())
	defer ts.Close()

	// 1. HTML dashboard serves Takt brand + SSE script.
	resp, err := http.Get(ts.URL + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /: err=%v resp=%v", err, resp)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "EventSource('/events')") || !strings.Contains(string(body), "#ff4d1a") {
		t.Fatalf("dashboard HTML missing SSE or brand gradient")
	}

	// 2. /api/status returns JSON StatusSummary.
	sresp, err := http.Get(ts.URL + "/api/status")
	if err != nil || sresp.StatusCode != 200 {
		t.Fatalf("GET /api/status: err=%v resp=%v", err, sresp)
	}
	var st model.StatusSummary
	if err := json.NewDecoder(sresp.Body).Decode(&st); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	sresp.Body.Close()
	if len(st.Machines) == 0 {
		t.Fatalf("expected local machine in /api/status")
	}

	// 3. /events emits SSE data frame immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/events", nil)
	eresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer eresp.Body.Close()
	buf := make([]byte, 512)
	n, _ := eresp.Body.Read(buf)
	if !strings.Contains(string(buf[:n]), "data: {") {
		t.Fatalf("expected SSE data frame, got %q", string(buf[:n]))
	}
}

func TestOrphanQueuedJobDroppedAndWaitReasonShown(t *testing.T) {
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	linkWorker(t, c, "workstation", true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.ServeUnix(ctx) }()
	time.Sleep(100 * time.Millisecond)

	client := NewClient(stateDir)
	// Submit a job requiring a feature only an offline machine has, so it
	// stays queued (one no machine has is refused at submit).
	if err := c.AddMachine(model.Machine{Name: "away", OS: "linux", Features: []string{"linux", "nonexistent-os"}}); err != nil {
		t.Fatal(err)
	}
	j, err := client.Submit(ctx, model.Job{
		Command:  "echo never-fits",
		Kind:     "darwin-only",
		Detached: false,
		Priority: model.PriorityCheck,
		Needs:    model.Needs{Cores: 1, MemMB: 128, Features: []string{"nonexistent-os"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify WaitReason is populated in Status().
	st, err := client.Status(ctx)
	if err != nil || len(st.Queued) != 1 || !strings.Contains(st.Queued[0].WaitReason, "needs nonexistent-os") {
		t.Fatalf("expected WaitReason 'needs nonexistent-os', got %+v err=%v", st.Queued, err)
	}

	// Start waiting, then disconnect the waiter -> queued non-detached job must be cancelled.
	wctx, wcancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer wcancel()
	_, _ = client.Wait(wctx, j.ID)
	time.Sleep(150 * time.Millisecond)

	after, err := client.Wait(ctx, j.ID)
	if err != nil || after.State != model.StateCancelled {
		t.Fatalf("expected orphan queued job to be cancelled on waiter disconnect, got state=%s err=%v", after.State, err)
	}
	if after.Reason != ReasonRunEnded {
		t.Errorf("reason %q", after.Reason)
	}

	// Ctrl+C in its takt run says so: it read "orphan: submitter pid 8688
	// exited" in takt status.
	k, err := client.Submit(ctx, model.Job{Command: "echo never-fits", Kind: "ctrl-c", Detached: true, Needs: model.Needs{Cores: 1, MemMB: 128, Features: []string{"nonexistent-os"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CancelInterrupted(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := client.Wait(ctx, k.ID); err != nil || got.State != model.StateCancelled || got.Reason != "you stopped it (Ctrl+C)" {
		t.Fatalf("ctrl-c: %s %q %v", got.State, got.Reason, err)
	}
}

func TestArtifactCollectionCopiesFilesBack(t *testing.T) {
	hostJobs(t)
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	linkWorker(t, c, "workstation", true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.ServeUnix(ctx) }()
	time.Sleep(100 * time.Millisecond)

	submitDir := t.TempDir()
	client := NewClient(stateDir)
	j, err := client.Submit(ctx, model.Job{
		Command:   `mkdir -p renders && printf 'fake-mp4-bytes' > renders/demo.mp4`,
		WorkDir:   submitDir,
		Kind:      "render-test",
		Artifacts: []string{"renders/*.mp4"},
		Priority:  model.PriorityCheck,
		Here:      true, Needs: model.Needs{Cores: 1, MemMB: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()
	done, err := client.Wait(wctx, j.ID)
	if err != nil || done.State != model.StateDone {
		t.Fatalf("render job failed: err=%v job=%+v", err, done)
	}
	got, err := os.ReadFile(filepath.Join(submitDir, "renders", "demo.mp4"))
	if err != nil || string(got) != "fake-mp4-bytes" {
		t.Fatalf("expected renders/demo.mp4 back in submitDir, got %q err=%v", string(got), err)
	}
}
