package coord

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// slowCoordinator takes every call and lets it hang; it answers "/alive"
// while alive says so.
func slowCoordinator(t *testing.T, alive func() bool) *Client {
	t.Helper()
	quiet, every, answer, tick := quietFor, goneAskEvery, goneAnswer, awakeTick
	quietFor, goneAskEvery, goneAnswer, awakeTick = 200*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { quietFor, goneAskEvery, goneAnswer, awakeTick = quiet, every, answer, tick })
	t.Setenv(GoneAfterEnv, "1s")
	dir := socketDir(t)
	l, err := net.Listen("unix", SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/alive" && alive() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/logs") {
			w.Header().Set(followHeader, string(model.StateRunning))
			_ = http.NewResponseController(w).Flush()
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return NewClient(dir)
}

// A coordinator that hangs keeps its connections open, and every wait ends
// all the same.
func TestWaitsEndWhenTheCoordinatorHangs(t *testing.T) {
	never := func() bool { return false }
	for name, wait := range map[string]func(context.Context, *Client) error{
		"wait":   func(ctx context.Context, c *Client) error { _, err := c.Wait(ctx, "j"); return err },
		"follow": func(ctx context.Context, c *Client) error { _, err := c.FollowLogs(ctx, "j", io.Discard); return err },
		"until": func(ctx context.Context, c *Client) error {
			_, err := c.LogsUntil(ctx, "j", regexp.MustCompile("x"), nil, nil)
			return err
		},
		"output": func(ctx context.Context, c *Client) error {
			ctx, done := c.Attend(ctx, nil)
			defer done()
			return AskAgain(ctx, time.Minute, func() error { _, err := c.MarkedLogs(ctx, "j"); return err }, func(error) {})
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := slowCoordinator(t, never)
			said := 0
			ctx, done := c.Attend(t.Context(), func() { said++ })
			start := time.Now()
			err := wait(ctx, c)
			done()
			var gone *GoneError
			if !errors.As(err, &gone) || gone.For != time.Second || time.Since(start) < gone.For || said != 1 {
				t.Errorf("%v after %s, said %d times", err, time.Since(start), said)
			}
			if err := wait(t.Context(), c); !errors.As(err, &gone) {
				t.Errorf("without Attend: %v", err)
			}
		})
	}
}

// The job may be in: its submit never reads as "no coordinator", for which
// the command would run here as well.
func TestASubmitToAHangingCoordinatorIsUnknown(t *testing.T) {
	c := slowCoordinator(t, func() bool { return false })
	ctx, done := c.Attend(t.Context(), nil)
	defer done()
	_, err := c.Submit(ctx, model.Job{Command: "true"})
	var unanswered *SubmitUnansweredError
	if !errors.As(err, &unanswered) || Unreachable(err) {
		t.Errorf("unreachable %v: %v", Unreachable(err), err)
	}
}

// An open connection says nothing for as long as its job runs, and one
// answer to the question whether the coordinator is there starts the time
// over.
func TestAWaitOutlastsAQuietCoordinator(t *testing.T) {
	start := time.Now()
	var asked atomic.Int32
	c := slowCoordinator(t, func() bool {
		asked.Add(1)
		since := time.Since(start) % time.Second
		return since < 200*time.Millisecond // away for 0.8 s of each
	})
	said := 0
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, done := c.Attend(ctx, func() { said++ })
	_, err := c.Wait(ctx, "j")
	done()
	var gone *GoneError
	if errors.As(err, &gone) || ctx.Err() == nil || said != 1 {
		t.Errorf("%v after %s and %d questions, said %d times", err, time.Since(start), asked.Load(), said)
	}
}

func TestTimeAsleepIsNotCounted(t *testing.T) {
	now := time.Now()
	if d := awakeSince(now, now.Add(8*time.Hour)); d != 2*awakeTick {
		t.Errorf("a night counts for %s", d)
	}
	if d := awakeSince(now, now.Add(awakeTick)); d != awakeTick {
		t.Errorf("a tick counts for %s", d)
	}
}

func TestGoneAfter(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 30 * time.Minute, "2h": 2 * time.Hour, "10s": 10 * time.Second, "9s": 0, "soon": 0, "-1h": 0} {
		t.Setenv(GoneAfterEnv, in)
		d, err := GoneAfter()
		if want == 0 && (err == nil || d != DefaultGoneAfter) || want != 0 && (err != nil || d != want) {
			t.Errorf("%q: %s, %v", in, d, err)
		}
	}
}
