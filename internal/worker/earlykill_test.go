//go:build !windows

package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A job that is over before its memory was read once.
func execUnread(t *testing.T, req ExecRequest, cgroup string) ExecResult {
	t.Helper()
	oldPoll, oldScopes, oldDir := oomPollInterval, systemdScopes, jobCgroupDir
	oomPollInterval = time.Hour
	systemdScopes = func() bool { return false }
	jobCgroupDir = func(string, string) string { return cgroup }
	t.Cleanup(func() { oomPollInterval, systemdScopes, jobCgroupDir = oldPoll, oldScopes, oldDir })
	req.JobID = "early-kill"
	if req.WorkDir == "" {
		req.WorkDir = t.TempDir()
	}
	var out bytes.Buffer
	return Exec(context.Background(), req, &out)
}

// Without a reading, nothing says that memory ended a job: it ends as what
// it is, with its own exit code.
func TestAKillBeforeTheFirstReadingIsNoCapHit(t *testing.T) {
	sizes := map[string]ExecRequest{
		"no size": {},
		"a size":  {MemMB: 1024},
		"a guess": {MemMB: 2048, MemLimitMB: 24 << 10, MemKeepMB: 4096, MemSafetyMB: 4096},
	}
	for name, req := range sizes {
		t.Run("killed from outside, "+name, func(t *testing.T) {
			dir := t.TempDir()
			req := req
			req.WorkDir = dir
			req.Command = "echo $$ > pid.new; mv pid.new pid; exec sleep 30"
			go func() {
				for range 1000 {
					b, err := os.ReadFile(filepath.Join(dir, "pid"))
					if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && perr == nil {
						_ = syscall.Kill(pid, syscall.SIGKILL)
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			if res := execUnread(t, req, ""); res.ExitCode != 137 || res.FailReason != "" || res.InfraError != "" || res.OOMKills != 0 {
				t.Fatalf("got %+v, want exit 137 and nothing else", res)
			}
		})
		t.Run("exits 137 by itself, "+name, func(t *testing.T) {
			req.WorkDir, req.Command = t.TempDir(), "exit 137"
			if res := execUnread(t, req, ""); res.ExitCode != 137 || res.FailReason != "" || res.InfraError != "" || res.OOMKills != 0 {
				t.Fatalf("got %+v, want exit 137 and nothing else", res)
			}
		})
	}
}

// Only a cgroup that had a cap, and went before its kills were counted,
// still speaks for the cap.
func TestAKillWithItsCgroupGoneIsACapHitOnlyUnderACap(t *testing.T) {
	for name, c := range map[string]struct {
		max    string
		goes   bool
		capHit bool
	}{
		"capped and gone":   {"1073741824\n", true, true},
		"capped, read":      {"1073741824\n", false, false},
		"no cap, gone":      {"max\n", true, false},
		"cap unknown, gone": {"", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := fakeCgroup(t, filepath.Join(t.TempDir(), "takt-early-kill-r0.scope"), 0)
			if c.max != "" {
				if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(c.max), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := "sleep 0.3; kill -9 $$"
			if c.goes {
				cmd = "sleep 0.3; rm -r '" + dir + "'; kill -9 $$"
			}
			res := execUnread(t, ExecRequest{MemMB: 1024, Command: cmd}, dir)
			if res.ExitCode != 137 || res.InfraError != "" || IsCapHit(res.FailReason) != c.capHit {
				t.Fatalf("got %+v, want cap hit %v", res, c.capHit)
			}
		})
	}
}
