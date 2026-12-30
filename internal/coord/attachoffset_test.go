package coord

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

func openLog(t *testing.T) (string, *os.File) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "job.log")
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return log, f
}

func TestReattachStartsFromTheJobsOwnOutputNotTheLogSize(t *testing.T) {
	log, f := openLog(t)
	_, _ = joblog.Notes(f).Write([]byte("takt: the link to gpubox dropped\n"))
	if got := readAttachOffset(log); got != 0 {
		t.Fatalf("with a note and no output yet, reattach would start at %d", got)
	}
	cw := &countingWriter{w: f, log: log}
	_, _ = cw.Write([]byte("hello\n"))
	cw.end(true)
	_, _ = joblog.Notes(f).Write([]byte("takt: the link to gpubox dropped\n"))
	if got := readAttachOffset(log); got != 6 {
		t.Fatalf("reattach would start at %d, want 6 (the job's output, not the log's size)", got)
	}
}

// crashing is a log whose coordinator dies in its last write, having made
// the first part of it.
type crashing struct {
	w     io.Writer
	calm  int // writes until then
	makes int
}

func (c *crashing) Write(p []byte) (int, error) {
	if c.calm--; c.calm >= 0 {
		return c.w.Write(p)
	}
	_, _ = c.w.Write(p[:c.makes])
	panic("crash")
}

// A coordinator that crashes before, in or after a write to the log, with
// the write not confirmed, goes on where the log ends.
func TestACrashAroundAWriteNeitherLosesNorDoublesOutput(t *testing.T) {
	const sent = "one\ntwo\nthree\n"
	for makes := range len("two\n") + 1 {
		log, f := openLog(t)
		_, _ = joblog.Notes(f).Write([]byte("takt: a note\n"))
		func() {
			defer func() { _ = recover() }()
			cw := &countingWriter{w: &crashing{w: f, calm: 1, makes: makes}, log: log}
			_, _ = cw.Write([]byte("one\n"))
			_, _ = cw.Write([]byte("two\n"))
		}()
		at := readAttachOffset(log)
		cw := &countingWriter{w: f, base: at, log: log}
		_, _ = cw.Write([]byte(sent[at:]))
		cw.end(false)
		var out bytes.Buffer
		raw, _ := os.ReadFile(log)
		_ = joblog.Split(string(raw), &out, io.Discard)
		if out.String() != sent {
			t.Errorf("%d bytes made it: the output is %q", makes, out.String())
		}
	}
}

// What a worker sends may be cut anywhere, in the middle of one of its own
// marks too, and the coordinator's note of the dropped link comes there.
func TestALinkThatDropsInsideAMarkKeepsTheOutputWhole(t *testing.T) {
	var sent bytes.Buffer
	fmt.Fprint(&sent, "one\n")
	fmt.Fprint(joblog.Notes(&sent), "takt: short of memory\n")
	fmt.Fprint(&sent, "two\n\x1b")
	for cut := range sent.Len() + 1 {
		log, f := openLog(t)
		cw := &countingWriter{w: f, log: log}
		_, _ = cw.Write(sent.Bytes()[:cut])
		cw.end(true)
		fmt.Fprint(joblog.Notes(f), "\ntakt: the link dropped\n")
		cw = &countingWriter{w: f, base: cw.n, log: log}
		_, _ = cw.Write(sent.Bytes()[cw.base:])
		cw.end(false)
		var out bytes.Buffer
		raw, _ := os.ReadFile(log)
		_ = joblog.Split(string(raw), &out, io.Discard)
		if out.String() != "one\ntwo\n\x1b" {
			t.Errorf("cut after %d bytes: the output is %q", cut, out.String())
		}
	}
}

// A coordinator that restarts before a job printed anything, with a note of
// Takt's in its log already, gets all of its output.
func TestANoteBeforeTheFirstOutputCostsNoOutput(t *testing.T) {
	hostJobs(t)
	stateDir, goOn := t.TempDir(), filepath.Join(t.TempDir(), "go-on")
	c1, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	linkWorker(t, c1, "gpubox", false)
	c1.StartLoops()
	j, err := c1.Submit(model.Job{
		Command: fmt.Sprintf("touch %q; while [ ! -e %q ]; do sleep 0.1; done; echo finished", goOn+".runs", goOn),
		Kind:    "quiet", Detached: true, Needs: model.Needs{Cores: 1, MemMB: 256},
	})
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(goOn + ".runs"); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the job didn't start")
		}
	}
	appendJobLog(filepath.Join(c1.logsDir, j.ID+".log"), "a note longer than the job's whole output")
	c1.Close()

	c2, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	c2.StartLoops()
	linkWorker(t, c2, "gpubox", false)
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done, err := c2.Wait(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(done.LogPath)
	var out strings.Builder
	_ = joblog.Split(string(raw), &out, io.Discard)
	if done.State != model.StateDone || out.String() != "finished\n" {
		t.Fatalf("%s (%s), output %q", done.State, done.Reason, out.String())
	}
}

func TestOutputPositionLastsUntilPrune(t *testing.T) {
	c, j, m := onceJob(t, "", nil)
	j.LogPath = filepath.Join(c.logsDir, j.ID+".log")
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attachOffsetPath(j.LogPath), []byte("123"), 0600); err != nil {
		t.Fatal(err)
	}
	c.finishJob(j.ID, model.StateDone, 0, 0, 0, 0, "", "", m)
	if got := readAttachOffset(j.LogPath); got != 123 {
		t.Errorf("restart would replay from %d", got)
	}
	done, _, _ := c.store.GetJob(j.ID)
	done.EndedAt = time.Now().Add(-2 * KeepJobsFor)
	if err := c.store.SaveJob(done); err != nil {
		t.Fatal(err)
	}
	c.prune()
	if _, err := os.Stat(attachOffsetPath(j.LogPath)); !os.IsNotExist(err) {
		t.Fatalf("offset after prune: %v", err)
	}
}

func TestARejectedLogWriteKeepsTheLastPosition(t *testing.T) {
	log, file := openLog(t)
	cw := &countingWriter{w: file, log: log}
	if _, err := io.WriteString(cw, "first"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(cw, "second"); err == nil {
		t.Fatal("accepted a write on a closed log")
	}
	cw.end(true)
	if got := readAttachOffset(log); got != 5 {
		t.Fatalf("resume from %d, want 5", got)
	}
}

func TestLocalOutputFailureEndsTheRun(t *testing.T) {
	for _, what := range []string{"log", "offset", "flush"} {
		t.Run(what, func(t *testing.T) {
			c, j, _ := onceJob(t, "", nil)
			j.LogPath = filepath.Join(c.logsDir, j.ID+".log")
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			stopped := make(chan struct{}, 1)
			commands := testWorkerCalls(j.Machine)
			commands["attach"] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
				calls.Add(1)
				data := "worker output"
				if what == "flush" {
					data = "\x1b"
				}
				_, err := io.WriteString(out, data)
				return worker.ExecResult{}, err
			}
			c.stopFn = func(model.Machine, string) { stopped <- struct{}{} }
			linkWorkerCalls(t, c, j.Machine, false, commands)
			m, _, _ := c.store.GetMachine(j.Machine)
			block := attachOffsetPath(j.LogPath)
			if what == "log" {
				block = j.LogPath
			}
			if err := os.Mkdir(block, 0700); err != nil {
				t.Fatal(err)
			}
			go c.attachAndFinish(j, m, 0, 0)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			got, err := c.Wait(ctx, j.ID)
			if err != nil || got.State != model.StateInterrupted || got.ExitCode != model.ExitJobInterrupted {
				t.Fatalf("waiting: %s %s %v", got.State, got.Reason, err)
			}
			select {
			case <-stopped:
			case <-ctx.Done():
				t.Fatal("worker never stopped")
			}
			if what != "log" && calls.Load() != 1 {
				t.Fatalf("%d attachments", calls.Load())
			}
			if _, err := c.Submit(model.Job{Command: "next"}); err == nil || !strings.Contains(err.Error(), "disk space") {
				t.Fatal("accepted more work after losing output")
			}
		})
	}
}

func TestAFullDatabaseEndsWaitAndFollow(t *testing.T) {
	for _, restart := range []bool{false, true} {
		c, err := New(Config{StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { c.Close() }()
		srv := httptest.NewServer(c.routes())
		defer srv.Close()
		client := &Client{http: srv.Client(), base: srv.URL}
		j := renderJob(t.TempDir())
		j.ID, j.State, j.Machine = "once", model.StateRunning, "m1"
		j.DedupeKey = dedupeKey(j)
		j.LogPath = filepath.Join(c.logsDir, j.ID+".log")
		j.CreatedAt, j.StartedAt = time.Now(), time.Now()
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
		shared, err := c.Submit(renderJob(t.TempDir()))
		if err != nil || shared.AttachedTo != j.ID {
			t.Fatal("no shared job", err)
		}
		db, err := sql.Open("sqlite", filepath.Join(c.stateDir, "takt.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("CREATE TRIGGER full BEFORE UPDATE ON jobs BEGIN SELECT RAISE(FAIL, 'disk full'); END"); err != nil {
			t.Fatal(err)
		}
		c.finishJob(j.ID, model.StateDone, 0, 0, 0, 0, "", "", model.Machine{Name: j.Machine})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		for _, id := range []string{j.ID, shared.ID} {
			got, err := client.Wait(ctx, id)
			if err != nil || got.State != model.StateInterrupted {
				t.Fatalf("wait on %s: %s %v", id, got.State, err)
			}
			if _, err := client.FollowLogs(ctx, id, io.Discard); err != nil {
				t.Fatal("follow", err)
			}
		}
		if restart {
			srv.Close()
			c.Close()
			restarted, err := New(Config{StateDir: c.stateDir})
			if err != nil {
				t.Fatal(err)
			}
			c = restarted
			if got, err := c.Wait(ctx, j.ID); err != nil || got.State != model.StateInterrupted {
				t.Fatalf("after restart while full: %v %v", got.State, err)
			}
		}
		if _, err := db.Exec("DROP TRIGGER full"); err != nil {
			t.Fatal(err)
		}
		c.scheduleTick()
		for _, id := range []string{j.ID, shared.ID} {
			if done, _, _ := c.store.GetJob(id); done.State != model.StateInterrupted {
				t.Fatalf("restart=%v: %s still %s after space returned", restart, id, done.State)
			}
		}
	}
}
