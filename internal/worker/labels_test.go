package worker

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
)

type countingReader struct{ n int }

func (r *countingReader) Read(p []byte) (int, error) {
	r.n += len(p)
	return 0, io.EOF
}

// Nothing of a job this machine doesn't accept is read, whichever call
// brings it, whatever the coordinator thought.
func TestTheWorkerReadsNothingOfAJobItRefuses(t *testing.T) {
	t.Setenv("TAKT_STATE_DIR", t.TempDir())
	calls := Calls("m")
	ctx := context.Background()
	if _, err := calls["accept-labels"](ctx, []string{"work"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	refused := func(when string) {
		t.Helper()
		for _, args := range [][]string{
			{"start"}, {"mirror-haves", "abc"}, {"receive-bundle", "abc"}, {"receive-snapshot", "abc", "refs/x=1"},
			{"fetch-canary", "1"}, {"windows-vm", "start"},
		} {
			for _, labels := range [][]string{nil, {"personal"}, {"personal", "work"}} {
				var in countingReader
				_, err := calls["labelled"](ctx, LabelledCall(labels, args...)[1:], &in, io.Discard)
				if labels == nil {
					_, err = calls[args[0]](ctx, args[1:], &in, io.Discard)
				}
				if err == nil || !strings.Contains(err.Error(), "accept") {
					t.Errorf("%s: %s, labelled %v: %v", when, args[0], labels, err)
				}
				if in.n != 0 {
					t.Errorf("%s: %s read its input", when, args[0])
				}
			}
		}
	}
	refused("with a list")
	in := &countingReader{}
	if _, err := calls["labelled"](ctx, LabelledCall([]string{"work"}, "start")[1:], in, io.Discard); in.n == 0 {
		t.Errorf("an accepted job wasn't read: %v", err)
	}
	if err := os.WriteFile(acceptLabelsPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("with a broken list")
}
