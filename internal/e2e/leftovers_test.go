//go:build !windows

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// leftPID is the process a job of the tests below left behind, which wrote
// its number to file.
func (f *fleet) leftPID(file string) int {
	f.t.Helper()
	pid := 0
	f.until("the job left a process", 90*time.Second, func() bool {
		raw, _ := os.ReadFile(file)
		pid, _ = strconv.Atoi(trim(string(raw)))
		return pid > 1
	})
	return pid
}

func running(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return len(out) > 0 && !strings.HasPrefix(string(out), "Z")
}

func (f *fleet) jobLog(j model.Job) string {
	raw, _ := os.ReadFile(j.LogPath)
	return string(raw)
}

// Whichever way a job leaves a process behind, and whichever way it ends,
// nothing of it runs once it is over, and its exit code is its own.
func TestNothingAJobStartedOutlivesIt(t *testing.T) {
	f := newFleet(t, "desk")
	n := 0
	for _, leave := range []struct{ name, cmd string }{
		{"background", `sleep 300 >/dev/null 2>&1 & echo $! >%s`},
		{"nohup", `nohup sleep 300 >/dev/null 2>&1 & echo $! >%s`},
		{"own session", `perl -e 'use POSIX; exit if fork; POSIX::setsid(); open F, ">%s"; print F $$; close F; close STDOUT; close STDERR; sleep 300'`},
	} {
		start := func(then string, flags ...string) (string, int) {
			n++
			file := filepath.Join(f.dir, fmt.Sprintf("left-%d", n))
			id := f.submit(fmt.Sprintf(leave.cmd, file)+"\n"+then, append(flags, "--name", fmt.Sprintf("left-%d", n))...)
			return id, f.leftPID(file)
		}
		gone := func(how, id string, pid int) {
			t.Helper()
			f.until("nothing is left of a job "+how+" ("+leave.name+")", 40*time.Second, func() bool { return !running(pid) })
			f.until("the log of the job "+how+" ("+leave.name+") says so", 20*time.Second, func() bool {
				return strings.Count(f.jobLog(f.job(id)), "takt: ended 1 process this job left running") == 1
			})
		}

		id, pid := start("exit 7")
		if j := f.wait(id); running(pid) || j.State != model.StateFailed || j.ExitCode != 7 {
			t.Errorf("%s: over with its process running: %v, %s, exit %d", leave.name, running(pid), j.State, j.ExitCode)
		}
		gone("that ended", id, pid)

		id, pid = start("sleep 300", "--timeout", "15")
		if j := f.wait(id); j.State.Terminal() && j.State == model.StateDone {
			t.Errorf("%s: %+v", leave.name, j)
		}
		f.until("nothing is left of a job past its limit ("+leave.name+")", 40*time.Second, func() bool { return !running(pid) })

		id, pid = start("sleep 300")
		time.Sleep(time.Second)
		f.must(f.takt("cancel", id))
		if j := f.wait(id); j.State != model.StateCancelled {
			t.Errorf("%s: cancelled, it is %s", leave.name, j.State)
		}
		f.until("nothing is left of a cancelled job ("+leave.name+")", 40*time.Second, func() bool { return !running(pid) })
		if leave.name == "own session" { // the others ended with the shell they were still under
			gone("that was cancelled", id, pid)
		}

		id, pid = start("sleep 300")
		time.Sleep(time.Second)
		f.must(f.takt("machine", "set", "desk", "--jobs", "off"))
		f.until("nothing is left of a job on a stopped machine ("+leave.name+")", 40*time.Second, func() bool { return !running(pid) })
		f.must(f.takt("cancel", id))
		f.must(f.takt("machine", "set", "desk", "--jobs", "on"))
		f.untilOnline("desk")
	}
}

// The room of a cancelled job is given to the next one only when its last
// process is gone, though the job itself is over at once.
func TestACancelledJobsRoomStaysTakenUntilItIsGone(t *testing.T) {
	f := newFleet(t, "desk")
	m, _ := f.machine("desk")
	all := fmt.Sprint(m.Cores)
	file := filepath.Join(f.dir, "stubborn")
	id := f.submit(`perl -e '$SIG{TERM} = "IGNORE"; use POSIX; exit if fork; POSIX::setsid(); open F, ">`+file+`"; print F $$; close F; close STDOUT; close STDERR; sleep 300'; sleep 300`, "--cores", all)
	pid := f.leftPID(file)
	f.must(f.takt("cancel", id))
	if j := f.wait(id); j.State != model.StateCancelled || !running(pid) {
		t.Fatalf("%s, its process running: %v", j.State, running(pid))
	}
	next := f.wait(f.submit(fmt.Sprintf(`if kill -0 %d 2>/dev/null; then echo overlap; fi; echo ran`, pid), "--cores", all))
	if log := f.jobLog(next); next.State != model.StateDone || strings.Contains(log, "overlap") || !strings.Contains(log, "ran") {
		t.Errorf("%s: %s", next.State, log)
	}
}

// A job sees what it brings and what its machine's owner names, not what
// else was in the environment its worker started in.
func TestAJobDoesntSeeItsWorkersEnvironment(t *testing.T) {
	f := newFleet(t)
	f.addWorker(&machine{name: "desk", env: []string{"STARTER_TOKEN=hidden", "TAKT_SOMETHING=hidden",
		"TOOL_HOME=/opt/tool", "SDK_ONE=1", "TAKT_JOB_ENV=TOOL_HOME,SDK_* TAKT_SOMETHING"}})
	j := f.wait(f.submit("env; exit 0", "--env", "BROUGHT=yes"))
	log := "\n" + f.jobLog(j)
	for _, want := range []string{"\nBROUGHT=yes\n", "\nTOOL_HOME=/opt/tool\n", "\nSDK_ONE=1\n", "\nPATH=", "\nHOME=", "\nTMPDIR=", "\nTAKT_JOB_ID="} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in\n%s", want, log)
		}
	}
	for _, bad := range []string{"hidden", "STARTER_TOKEN", "TAKT_SOMETHING"} {
		if strings.Contains(log, bad) {
			t.Errorf("the job sees %s", bad)
		}
	}
}

// What a job can do with its machine's token, which it can read: run the
// fleet while the machine is trusted, and only its own machine once it
// isn't.
func TestWhatAMachinesTokenAllows(t *testing.T) {
	f := newFleet(t, "desk", "build")
	if _, errOut, code := f.taktAs("build", "machine", "set", "desk", "--auto-sleep", "off"); code != 0 {
		t.Errorf("a trusted machine changes another: exit %d: %s", code, errOut)
	}
	f.must(f.takt("machine", "set", "build", "--trusted", "off"))
	for _, args := range [][]string{
		{"machine", "set", "desk", "--auto-sleep", "on"},
		{"machine", "set", "build", "--trusted", "on"},
		{"join-command"},
		{"remove", "desk"},
		{"run", "--detach", "-q", "--machine", "desk", "--", "true"},
	} {
		if out, errOut, code := f.taktAs("build", args...); code == 0 || !strings.Contains(errOut, "trusted") {
			t.Errorf("%s from a machine that isn't trusted: exit %d: %s%s", strings.Join(args, " "), code, out, errOut)
		}
	}
	theirs := f.submit("sleep 60", "--machine", "desk")
	if _, _, code := f.taktAs("build", "cancel", theirs); code == 0 {
		t.Error("it cancels another machine's job")
	}
	f.must(f.takt("cancel", theirs))
	if _, ok := f.machine("desk"); !ok {
		t.Error("desk is gone")
	}
}
