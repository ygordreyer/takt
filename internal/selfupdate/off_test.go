package selfupdate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type countingRunner struct{ calls int }

func (r *countingRunner) Output(context.Context, []string, string, ...string) (string, error) {
	r.calls++
	return "", nil
}
func (r *countingRunner) Has(string) bool { return true }

func TestOffReadsItsSetting(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "false": false, "1": true, "true": true, "yes": true} {
		t.Setenv(OffEnv, v)
		if Off() != want {
			t.Errorf("%s=%q: Off() = %v", OffEnv, v, !want)
		}
	}
}

// With updates off, no package manager runs, nothing is downloaded, and
// root is asked for nothing.
func TestOffGetsAndInstallsNothing(t *testing.T) {
	t.Setenv(OffEnv, "1")
	r := &countingRunner{}
	res := Apply(context.Background(), Owner{Manager: Homebrew, Package: "takt", Path: "/x/takt"}, "1.0.0", "1.1.0", r)
	if res.OK || r.calls != 0 {
		t.Fatalf("the package manager ran %d times: %+v", r.calls, res)
	}
	if !strings.Contains(res.Detail, "1.0.0") || !strings.Contains(res.Detail, "1.1.0") {
		t.Fatalf("the refusal doesn't name both versions: %q", res.Detail)
	}
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { gets++ }))
	defer srv.Close()
	t.Setenv("TAKT_RELEASE_URL", srv.URL)
	f := &Fetcher{Client: srv.Client()}
	if _, err := f.Build(context.Background(), "1.1.0", "takt-linux-amd64"); !errors.Is(err, ErrOff) || gets != 0 {
		t.Fatalf("downloaded %d files: %v", gets, err)
	}
	state := t.TempDir()
	if err := WriteRequest(state, "1.1.0"); !errors.Is(err, ErrOff) {
		t.Fatalf("asked root for a package: %v", err)
	}
	if _, ok := TakeRequest(state); ok {
		t.Fatal("a request was left for root")
	}
}
