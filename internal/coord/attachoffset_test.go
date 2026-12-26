package coord

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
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
