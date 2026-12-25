package worker

import "testing"

func TestJobOfRunner(t *testing.T) {
	for _, w := range []struct {
		args []string
		want string
	}{
		{[]string{"/x/takt", "worker", "run-detached", "/c/jobs/20260102-a1-r12"}, "20260102-a1"},
		{[]string{"/x/takt", "worker", "run-detached", "/c/jobs/notes"}, ""},
		{[]string{"/x/takt", "worker", "serve"}, ""},
		{[]string{"vi", "worker", "run-detached"}, ""},
	} {
		if got := jobOfRunner(w.args); got != w.want {
			t.Errorf("%v: %q, want %q", w.args, got, w.want)
		}
	}
}
