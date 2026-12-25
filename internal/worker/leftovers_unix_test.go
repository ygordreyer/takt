//go:build !windows

package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLeftRunnerHelper is the runner of the tests below, a process of its
// own as on a real worker.
func TestLeftRunnerHelper(t *testing.T) {
	if dir := os.Getenv("TAKT_TEST_LEFT_RUNNER"); dir != "" {
		cgroupBases = func() []string { return nil }
		os.Exit(RunDetached(dir))
	}
}

// waysToLeave are commands that start something and leave it. Each writes
// the pid of what it leaves to $D/pid.
var waysToLeave = map[string]string{
	"background":     `sleep 300 >/dev/null 2>&1 & echo $! >$D/pid`,
	"holds output":   `sleep 300 & echo $! >$D/pid`,
	"nohup":          `nohup sleep 300 >/dev/null 2>&1 & echo $! >$D/pid`,
	"subshell":       `(sleep 300 >/dev/null 2>&1 & echo $! >$D/pid)`,
	"own session":    `perl -e 'use POSIX; if ($p = fork) { sleep 1; exit } POSIX::setsid(); open F, ">$ENV{D}/pid"; print F $$; close F; exec "sleep", "300"'`,
	"daemon":         `perl -e 'use POSIX; exit if fork; POSIX::setsid(); exit if fork; open F, ">$ENV{D}/pid"; print F $$; close F; close STDIN; close STDOUT; close STDERR; sleep 300'`,
	"no environment": `perl -e 'use POSIX; if ($p = fork) { sleep 1; exit } POSIX::setsid(); open F, ">$ENV{D}/pid"; print F $$; close F; close STDOUT; close STDERR; exec "env", "-i", "/bin/sleep", "300"'`,
	"ignores a stop": `perl -e '$SIG{TERM} = "IGNORE"; use POSIX; if ($p = fork) { sleep 1; exit } POSIX::setsid(); open F, ">$ENV{D}/pid"; print F $$; close F; close STDOUT; close STDERR; sleep 300'`,
}

type leftJob struct {
	dir, scratch string
	runner       *exec.Cmd
	ended        chan struct{}
}

func startLeftJob(t *testing.T, req ExecRequest) *leftJob {
	t.Helper()
	req.JobID, req.Attempt = fmt.Sprintf("left%d", time.Now().UnixNano()), 0
	dir := launchDir(t, req.JobID)
	j := &leftJob{dir: dir, scratch: t.TempDir(), ended: make(chan struct{})}
	req.Env = append(req.Env, "D="+j.scratch)
	raw, _ := json.Marshal(req)
	if err := os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	j.runner = exec.Command(os.Args[0], "-test.run=^TestLeftRunnerHelper$")
	j.runner.Env = append(os.Environ(), "TAKT_TEST_LEFT_RUNNER="+dir)
	j.runner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := j.runner.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = j.runner.Wait(); close(j.ended) }()
	t.Cleanup(func() {
		_ = j.runner.Process.Kill()
		if pid := j.pid(); pid > 1 && j.alive() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return j
}

func (j *leftJob) pid() int {
	raw, _ := os.ReadFile(filepath.Join(j.scratch, "pid"))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

func (j *leftJob) alive() bool {
	p, ok := readProc(j.pid())
	return ok && p.pid > 1 && !p.ended
}

func (j *leftJob) waitLeft(t *testing.T) {
	t.Helper()
	for range 600 {
		if j.pid() > 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the job started nothing")
}

// result waits for the job's result. Nothing of the job may run once it is
// there: that is when its memory and seats are given back.
func (j *leftJob) result(t *testing.T) (ExecResult, string) {
	t.Helper()
	for range 1200 {
		if raw, err := os.ReadFile(filepath.Join(j.dir, "result.json")); err == nil {
			if j.alive() {
				t.Errorf("the result is out while process %d still runs", j.pid())
			}
			var res ExecResult
			if err := json.Unmarshal(raw, &res); err != nil {
				t.Fatal(err)
			}
			log, _ := os.ReadFile(filepath.Join(j.dir, "output.log"))
			return res, string(log)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no result")
	return ExecResult{}, ""
}

const endedOne = "takt: ended 1 process this job left running"

// Whatever a job leaves behind is gone before its result is there, however
// the job ended, and its exit code stays its own.
func TestNothingOutlivesAJob(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("needs perl")
	}
	for way, leave := range waysToLeave {
		for how, end := range map[string]func(t *testing.T){
			"by itself": func(t *testing.T) {
				j := startLeftJob(t, ExecRequest{Command: leave + "\nexit 7"})
				res, log := j.result(t)
				if res.ExitCode != 7 || res.InfraError != "" || res.FailReason != "" {
					t.Errorf("result %+v", res)
				}
				if j.pid() < 2 || strings.Count(log, endedOne) != 1 {
					t.Errorf("pid %d, log %q", j.pid(), log)
				}
				if leftNow(j.dir) != 0 || openLeft(j.dir) != nil {
					t.Error("its record is still there")
				}
			},
			"time limit": func(t *testing.T) {
				j := startLeftJob(t, ExecRequest{Command: leave + "\nsleep 200", TimeoutSec: 4})
				res, _ := j.result(t)
				if j.pid() < 2 {
					t.Skip("this machine is too slow: the limit came first")
				}
				if res.ExitCode == 0 {
					t.Errorf("result %+v", res)
				}
			},
			"stopped": func(t *testing.T) { // a cancel and the stop switch both end here
				j := startLeftJob(t, ExecRequest{Command: leave + "\nsleep 200"})
				j.waitLeft(t)
				time.Sleep(1200 * time.Millisecond) // its own parent is gone by then
				if err := StopAttempt(strings.TrimSuffix(filepath.Base(j.dir), "-r0"), 0); err != nil {
					t.Fatal(err)
				}
				if j.alive() {
					t.Errorf("process %d still runs after the stop", j.pid())
				}
				<-j.ended
			},
			"runner killed": func(t *testing.T) {
				j := startLeftJob(t, ExecRequest{Command: leave + "\nsleep 200"})
				j.waitLeft(t)
				time.Sleep(1200 * time.Millisecond)
				_ = j.runner.Process.Kill()
				<-j.ended
				stopLeft(j.dir)()
				if j.alive() {
					t.Errorf("process %d still runs", j.pid())
				}
			},
		} {
			t.Run(way+"/"+how, func(t *testing.T) { end(t) })
		}
	}
}

// A job that leaves nothing says nothing, and one whose last output is
// still on its way keeps it.
func TestLeavingNothingSaysNothing(t *testing.T) {
	j := startLeftJob(t, ExecRequest{Command: `(sleep 0.5; echo late) & exit 3`})
	if res, log := j.result(t); res.ExitCode != 3 || log != "late\n" {
		t.Errorf("%+v %q", res, log)
	}
}

// Another job's processes, and those of the person at the machine, are left
// alone, one started by the same command and one with the mark's text among
// its arguments included.
func TestOnlyTheJobsOwnProcessesEnd(t *testing.T) {
	other := exec.Command("sleep", "300")
	other.Env = append(os.Environ(), jobMarkEnv+"=0123")
	other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	j := startLeftJob(t, ExecRequest{Command: `sleep 300 >/dev/null 2>&1 & echo $! >$D/pid; echo "$` + jobMarkEnv + `" >$D/mark; sleep 3`})
	j.waitLeft(t)
	var mark string
	for range 100 {
		raw, _ := os.ReadFile(filepath.Join(j.scratch, "mark"))
		if mark = strings.TrimSpace(string(raw)); mark != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	named := exec.Command("sh", "-c", "sleep 300; :", jobMarkEnv+"="+mark)
	named.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := named.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-named.Process.Pid, syscall.SIGKILL); _ = named.Wait() }()
	j.result(t)
	for _, c := range []*exec.Cmd{other, named} {
		if p, ok := readProc(c.Process.Pid); !ok || p.ended {
			t.Errorf("%v was ended", c.Args)
		}
	}
}

// A number the system gave to another process since is not signalled.
func TestAReusedNumberIsNotSignalled(t *testing.T) {
	c := exec.Command("sleep", "300")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	p, ok := readProc(c.Process.Pid)
	if !ok {
		t.Fatal("can't read it")
	}
	was := p.procID
	was.start--
	signalProc(was, syscall.SIGKILL)
	time.Sleep(100 * time.Millisecond)
	if p, ok := readProc(c.Process.Pid); !ok || p.ended {
		t.Error("it was ended")
	}
	dir := t.TempDir()
	j := &leftovers{dir: dir, mark: "m", root: was, runner: was, known: map[int]procID{was.pid: was}}
	j.startRecord()
	if got := openLeft(dir); got == nil || got.known[was.pid] != was || got.root != was || got.mark != "m" {
		t.Errorf("read back %+v", got)
	}
}

// A job that is paused (SIGSTOP) hasn't ended, and isn't treated so.
func TestAPausedJobIsLeftAlone(t *testing.T) {
	j := startLeftJob(t, ExecRequest{Command: `echo $$ >$D/pid; kill -STOP $$; exit 5`})
	j.waitLeft(t)
	time.Sleep(leftGrace + 2*time.Second)
	if !j.alive() {
		t.Error("it was ended while it was paused")
	}
	_ = syscall.Kill(j.pid(), syscall.SIGCONT)
	if res, log := j.result(t); res.ExitCode != 5 || log != "" {
		t.Errorf("%+v %q", res, log)
	}
}
