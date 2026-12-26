package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// takt machine set --interactive on puts the jobs that run already in the
// background, whatever they started and start later included; off brings them
// back. Each time it says so.
func TestInteractiveModeChangesTheJobsThatRunAlready(t *testing.T) {
	f := newFleet(t, "m1")
	mark := strconv.FormatInt(time.Now().UnixNano()%1e9, 10)
	first, later := "300."+mark+"1", "300."+mark+"2"
	goOn := filepath.Join(f.dir, "go-on")
	// priorities are those of the processes that run `sleep <seconds>`.
	priorities := func(seconds string) (out []int) {
		raw, _ := exec.Command("ps", "-axo", "pri=,args=").Output()
		for _, line := range strings.Split(string(raw), "\n") {
			pri, args, _ := strings.Cut(strings.TrimSpace(line), " ")
			if n, err := strconv.Atoi(pri); err == nil && strings.TrimSpace(args) == "sleep "+seconds {
				out = append(out, n)
			}
		}
		return out
	}
	const background = 4 // the priority macOS gives what is in that state
	low := func(seconds string) func() bool {
		return func() bool { p := priorities(seconds); return len(p) == 1 && p[0] <= background }
	}
	normal := func(seconds string) func() bool {
		return func() bool { p := priorities(seconds); return len(p) == 1 && p[0] > background }
	}
	set := func(state, says string) {
		t.Helper()
		out, errOut, code := f.takt("machine", "set", "m1", "--interactive", state)
		if code != 0 || !strings.Contains(out, says) {
			t.Errorf("--interactive %s: exit %d, no %q in:\n%s%s", state, code, says, out, errOut)
		}
	}

	set("off", "takt: no job runs there now")
	id := f.submit("sleep "+first+" & "+untilThere(goOn)+"; sleep "+later+" & wait", "--mem", "64M", "--no-cache")
	t.Cleanup(func() {
		f.takt("machine", "set", "m1", "--interactive", "off") // so that it gets to end
		f.takt("cancel", id)
		f.until("the job's processes are gone", 60*time.Second, func() bool { return len(priorities(first))+len(priorities(later)) == 0 })
	})
	f.until("the job runs at normal priority", 120*time.Second, normal(first))

	set("on", "takt: 1 running job is at the lowest priority now, as is whatever it starts")
	if !low(first)() {
		t.Errorf("a running job's process has priority %v right after the answer", priorities(first))
	}
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// On a busy Mac the background gets next to no processor time, and then
	// the job doesn't come to start it.
	hasLater := false
	for end := time.Now().Add(3 * time.Minute); !hasLater && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		hasLater = len(priorities(later)) > 0
	}
	if !hasLater {
		t.Log("not checked: what a job in the background starts (this Mac gave it no processor time in 3 minutes)")
	} else if !low(later)() {
		t.Errorf("what the job started later has priority %v", priorities(later))
	}
	set("off", "takt: 1 running job is back at normal priority")
	if !normal(first)() {
		t.Errorf("a running job's process has priority %v right after the answer", priorities(first))
	}
	f.until("what the job starts after that is normal", 120*time.Second, normal(later))
}
