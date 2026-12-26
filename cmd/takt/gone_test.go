package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

func TestAWaitWithoutACoordinatorExitsUnknown(t *testing.T) {
	msg, code := explain(jobErr("j1", &coord.GoneError{For: 30 * time.Minute}))
	if code != model.ExitJobInterrupted || !strings.Contains(msg, "for 30m,") || !strings.Contains(msg, "takt wait j1") {
		t.Errorf("exit %d: %s", code, msg)
	}
	other := errors.New("no")
	if err := waitGone("j1", other); err != other {
		t.Error(err)
	}
	for d, want := range map[time.Duration]string{20 * time.Second: "20s", 90 * time.Minute: "1h30m", 2 * time.Hour: "2h", 10 * time.Minute: "10m"} {
		if got := short(d); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

// The job is over and its coordinator went away before the output came: one
// line on that, and one for each thing that is left behind.
func TestAResultLeftBehindSaysHowToGetIt(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = w
	ctx, cancel := context.WithCancelCause(t.Context())
	lost := func() error {
		cancel(&coord.GoneError{For: time.Minute})
		return &coord.UnreachableError{}
	}
	first, second := askAgain(ctx, "j1", "output", "takt logs j1", lost), askAgain(ctx, "j1", "files", "takt artifacts j1", lost)
	os.Stderr = was
	_ = w.Close()
	said, _ := io.ReadAll(r)
	var gone *coord.GoneError
	if !errors.As(first, &gone) || !errors.As(second, &gone) {
		t.Errorf("%v, %v", first, second)
	}
	if want := "takt: gave up on j1's output: takt logs j1 brings them later\ntakt: gave up on j1's files: takt artifacts j1 brings them later\n"; string(said) != want {
		t.Errorf("said %q", said)
	}
}
