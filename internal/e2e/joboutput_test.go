//go:build !windows

package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// takt run's stdout is what the job wrote, byte for byte: what Takt has to
// say goes to stderr, a dropped link in the middle of a line included.
func TestAJobsOutputHoldsOnlyWhatItWrote(t *testing.T) {
	f := newFleet(t, "m1")
	if err := os.WriteFile(filepath.Join(f.repo, "takt.yml"), []byte("prepare: echo getting ready; echo and complaining >&2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goOn := filepath.Join(f.dir, "go-on")
	type result struct {
		out, errOut string
		code        int
	}
	run := func(command string, flags ...string) result {
		args := append([]string{"run", "--cores", "1", "--mem", "64M", "--no-cache", "--isolation", "native", "--feature", hostFeature()}, flags...)
		var r result
		r.out, r.errOut, r.code = f.takt(append(args, "--", command)...)
		return r
	}

	first := run(`printf 'hello\n'`) // its machine's first checkout
	if first.code != 0 || first.out != "hello\n" {
		t.Errorf("exit %d, stdout %q\nstderr: %s", first.code, first.out, first.errOut)
	}
	for _, said := range []string{"takt: preparing: echo getting ready", "\ngetting ready\n", "\nand complaining\n"} {
		if !strings.Contains(first.errOut, said) {
			t.Errorf("no %q on stderr:\n%s", said, first.errOut)
		}
	}

	ended := make(chan result, 1)
	go func() {
		ended <- run(`printf 'one\ntwo'; `+untilThere(goOn)+`; printf ' and three\n\n\033[1mfour\000\377'`, "--name", "dropped")
	}()
	logHas := func(text string) func() bool {
		return func() bool {
			st, err := f.client.Status(t.Context())
			if err != nil {
				return false
			}
			i := slices.IndexFunc(st.Running, func(j model.Job) bool { return j.Kind == "dropped" })
			return i >= 0 && strings.Contains(f.jobLog(st.Running[i]), text)
		}
	}
	f.until("the job wrote its first part", 120*time.Second, logHas("one\ntwo"))
	kill(f.machines["m1"].cmd)
	f.until("the link dropped", 60*time.Second, logHas("the link to m1 dropped"))
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.startWorker("m1")
	select {
	case r := <-ended:
		if want := "one\ntwo and three\n\n\x1b[1mfour\x00\xff"; r.code != 0 || r.out != want {
			t.Errorf("exit %d, stdout %q, want %q", r.code, r.out, want)
		}
		if !strings.Contains(r.errOut, "takt: the link to m1 dropped") {
			t.Errorf("stderr doesn't say that the link dropped:\n%s", r.errOut)
		}
	case <-time.After(180 * time.Second):
		t.Fatalf("the job didn't end\n%s", f.tail())
	}
}
