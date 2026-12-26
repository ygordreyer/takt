package coord

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// followTestJob serves a coordinator with one running job whose log says
// first, and returns a function that appends to that log.
func followTestJob(t *testing.T, first string) (*Coordinator, *Client, model.Job, func(string)) {
	t.Helper()
	was := followEvery
	followEvery = 20 * time.Millisecond
	t.Cleanup(func() { followEvery = was })
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = c.ServeUnix(ctx) }()
	time.Sleep(100 * time.Millisecond)
	j := model.Job{ID: "20261203-101500-0a1b2c3d", Command: "bin/dev", Kind: "dev", State: model.StateRunning,
		Machine: "workstation", CreatedAt: time.Now(), StartedAt: time.Now(),
		LogPath: filepath.Join(stateDir, "logs", "20261203-101500-0a1b2c3d.log")}
	if err := os.WriteFile(j.LogPath, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	add := func(s string) {
		f, err := os.OpenFile(j.LogPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = f.WriteString(s)
		f.Close()
	}
	return c, NewClient(stateDir), j, add
}

func endJob(t *testing.T, c *Coordinator, j model.Job, state model.JobState, code int) {
	t.Helper()
	j.State, j.ExitCode, j.EndedAt = state, code, time.Now()
	if err := c.store.SaveJob(j); err != nil {
		t.Error(err)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// takt logs --follow prints what a running job writes as it writes it,
// and returns when the job ends, with all of its log.
func TestFollowLogsStreamsUntilTheJobEnds(t *testing.T) {
	c, client, j, add := followTestJob(t, "compiling\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out syncBuf
	done := make(chan model.JobState, 1)
	go func() {
		state, err := client.FollowLogs(ctx, j.ID, &out)
		if err != nil {
			t.Error(err)
		}
		done <- state
	}()
	add("listening on :3000\n")
	for out.String() != "compiling\nlistening on :3000\n" {
		if ctx.Err() != nil {
			t.Fatalf("streamed %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("returned while the job still runs")
	case <-time.After(100 * time.Millisecond):
	}
	add("bye\n")
	endJob(t, c, j, model.StateFailed, 3)
	select {
	case state := <-done:
		if state != model.StateRunning || out.String() != "compiling\nlistening on :3000\nbye\n" {
			t.Fatalf("state %s, log %q", state, out.String())
		}
	case <-ctx.Done():
		t.Fatal("didn't return when the job ended")
	}

	// A job that's over: its whole log, at once, and its state.
	var again bytes.Buffer
	state, err := client.FollowLogs(ctx, j.ID, &again)
	if err != nil || state != model.StateFailed || again.String() != out.String() {
		t.Fatalf("over: %s %v %q", state, err, again.String())
	}
}

// takt logs --until returns the line as soon as it's written, while the
// job runs on, and says so when the job ends before any line matches.
func TestLogsUntilReturnsAtTheLine(t *testing.T) {
	c, client, j, add := followTestJob(t, "booting\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		time.Sleep(100 * time.Millisecond)
		add("Puma starting\n* Listening on http://0.0.0.0:3000\n")
	}()
	res, err := client.LogsUntil(ctx, j.ID, regexp.MustCompile(`Listening on`), nil, nil)
	if err != nil || !res.Matched || res.Line != "* Listening on http://0.0.0.0:3000" || res.WasOver != model.StateRunning {
		t.Fatalf("%+v %v", res, err)
	}
	if cur, _, _ := c.store.GetJob(j.ID); cur.State != model.StateRunning {
		t.Fatalf("the job must run on: %s", cur.State)
	}

	go func() {
		time.Sleep(100 * time.Millisecond)
		add("error: port taken")
		endJob(t, c, j, model.StateFailed, 1)
	}()
	res, err = client.LogsUntil(ctx, j.ID, regexp.MustCompile(`ready in \d+ms`), nil, nil)
	if err != nil || res.Matched {
		t.Fatalf("ended first: %+v %v", res, err)
	}
	// the last line, without a newline, counts too
	res, err = client.LogsUntil(ctx, j.ID, regexp.MustCompile(`^error: port`), nil, nil)
	if err != nil || !res.Matched || res.Line != "error: port taken" || res.WasOver != model.StateFailed {
		t.Fatalf("last line: %+v %v", res, err)
	}
}

// A line split across reads still matches whole, and every line before
// the match reaches the writer.
func TestLineMatcherJoinsSplitLines(t *testing.T) {
	var out bytes.Buffer
	called := false
	m := &lineMatcher{re: regexp.MustCompile(`^ready$`), w: &out, onMatch: func() { called = true }}
	for _, p := range []string{"one\nre", "ad", "y\nafter\n"} {
		_, _ = m.Write([]byte(p))
	}
	if !called || m.line != "ready" || out.String() != "one\nready\n" {
		t.Fatalf("%v %q %q", called, m.line, out.String())
	}
}
