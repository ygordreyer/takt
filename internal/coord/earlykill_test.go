//go:build !windows

package coord

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// A job killed in its first moments, or one that exits 137 by itself, ends
// as any failed job: its exit code, its files, and no more memory next time.
func TestAnEarlyKillEndsAsAnyFailedJob(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("TAKT_CACHE_DIR", cache)
	c, err := New(Config{StateDir: socketDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	linkWorker(t, c, "workstation", true)
	m, _, _ := c.store.GetMachine("workstation")

	for name, tc := range map[string]struct {
		command string
		memMB   int
	}{
		"killed":           {"echo out > result.txt; kill -9 $$", 0},
		"killed, sized":    {"echo out > result.txt; kill -9 $$", 1024},
		"exits 137":        {"echo out > result.txt; exit 137", 0},
		"exits 137, sized": {"echo out > result.txt; exit 137", 1024},
	} {
		t.Run(name, func(t *testing.T) {
			j := model.Job{ID: "20261202-000000-" + map[bool]string{true: "0000aaaa", false: "0000bbbb"}[tc.memMB > 0], Project: "p", Kind: name, RepoID: "r", SnapshotRef: "refs/takt/snap-1",
				Command: tc.command, State: model.StateRunning, Machine: m.Name, Needs: model.Needs{Cores: 1, MemMB: tc.memMB},
				WorkDir: t.TempDir(), Artifacts: []string{"*.txt"}, StartedAt: time.Now()}
			j.ID += string(name[0])
			root := filepath.Join(cache, "worktrees", j.RepoID, j.ID)
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			log, err := os.Create(filepath.Join(t.TempDir(), "log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			// What the coordinator reserves where the job names no size.
			capMB := cmp.Or(tc.memMB, 4096)
			res := worker.Exec(context.Background(), worker.ExecRequest{JobID: j.ID, Command: tc.command, WorkDir: root, MemMB: capMB}, log)
			c.completeJobExecution(context.Background(), j, m, res, capMB, log)

			got, _, _ := c.store.GetJob(j.ID)
			if got.State != model.StateFailed || got.ExitCode != 137 || got.Retries != 0 || got.Needs.MemMB != tc.memMB {
				t.Errorf("%s, exit %d, %d retries, %d MB, %q; want failed with 137", got.State, got.ExitCode, got.Retries, got.Needs.MemMB, got.Reason)
			}
			if b, _ := os.ReadFile(filepath.Join(j.WorkDir, "result.txt")); string(b) != "out\n" {
				t.Errorf("its file didn't come back: %q", b)
			}
			hist, err := c.store.LoadHistoryStats()
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, learned := sched.LearnedNeeds(got, hist); learned != 0 {
				t.Errorf("learned %d MB from a kill", learned)
			}
		})
	}
}
