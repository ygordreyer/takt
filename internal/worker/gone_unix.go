//go:build !windows

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// treeWatchEvery is how often the runner looks for processes its job
// started. A process that left the tree between two looks is found by its
// environment (attemptEnv) or, on Linux, its cgroup.
const treeWatchEvery = time.Second

// watchTree adds every process the runner's job starts to the attempt's
// record until the returned function is called, which looks once more. The
// record outlives the runner: one that is killed leaves behind who its job
// was.
func watchTree(dir string) (stop func()) {
	f, err := os.OpenFile(filepath.Join(dir, treeFile), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return func() {}
	}
	seen, written := map[int]treeProc{}, map[int]string{}
	look := func(last bool) {
		procs := listProcs()
		for _, p := range treeOf(procs, seen, os.Getpid()) {
			// Written at the second look, so the runner's own short
			// commands (this look's ps) don't fill the file.
			if was := seen[p.pid]; (last || was.start == p.start) && written[p.pid] != p.start {
				written[p.pid] = p.start
				fmt.Fprintf(f, "%d %d %s\n", p.pid, p.pgid, p.start)
			}
			seen[p.pid] = treeProc{p.pgid, p.start}
		}
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(treeWatchEvery)
		defer t.Stop()
		look(false)
		for {
			select {
			case <-quit:
				look(true)
				_ = f.Close()
				return
			case <-t.C:
				look(false)
			}
		}
	}()
	return func() { close(quit); <-done }
}

// treeProc is a process of a job as seen before: its number may be another
// process's by now, which its start time tells.
type treeProc struct {
	pgid  int
	start string
}

// treeOf returns the live processes of a job: those of known still running,
// everything below them or below root, the runner, and what is left of the
// process groups they led. root itself is not among them.
func treeOf(procs map[int]procInfo, known map[int]treeProc, root int) []procInfo {
	in, groups := map[int]bool{}, map[int]bool{}
	for pid, k := range known {
		p, alive := procs[pid]
		if alive && p.start == k.start {
			in[pid] = true
		}
		if !alive && k.pgid == pid {
			groups[pid] = true // a group keeps its leader's number after it ended
		}
	}
	for grew := true; grew; {
		grew = false
		for pid, p := range procs {
			if in[pid] || pid == root || pid <= 1 || pid == os.Getpid() {
				continue
			}
			if in[p.ppid] || in[p.pgid] || groups[p.pgid] || root > 1 && (p.ppid == root || p.pgid == root) {
				in[pid], grew = true, true
			}
		}
	}
	var out []procInfo
	for pid := range in {
		out = append(out, procs[pid])
	}
	return out
}

// leftPIDs lists an attempt's processes still running. ok is false when
// the machine's processes can't be read.
func leftPIDs(dir, jobID string, attempt int) (pids []int, ok bool) {
	procs := listProcs()
	if _, sane := procs[os.Getpid()]; !sane {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, treeFile))
	if err != nil {
		return nil, false
	}
	known := map[int]treeProc{}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.SplitN(line, " ", 3)
		if len(f) != 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		pgid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			known[pid] = treeProc{pgid, f[2]}
		}
	}
	runner := liveRunnerPID(dir, procs)
	if runner > 0 {
		pids = append(pids, runner)
	}
	for _, p := range treeOf(procs, known, runner) {
		pids = append(pids, p.pid)
	}
	marked, ok := markedPIDs(attemptEnv(jobID, attempt))
	if !ok {
		return nil, false
	}
	for _, pid := range marked {
		if pid != os.Getpid() {
			pids = append(pids, pid)
		}
	}
	return pids, true
}

// markedPIDs lists the processes whose environment has mark, among those
// this user may read.
func markedPIDs(mark string) ([]int, bool) {
	var out []int
	if runtime.GOOS == "linux" {
		dirs, err := os.ReadDir("/proc")
		if err != nil {
			return nil, false
		}
		for _, d := range dirs {
			pid, err := strconv.Atoi(d.Name())
			if err != nil {
				continue
			}
			env, _ := os.ReadFile(filepath.Join("/proc", d.Name(), "environ"))
			if strings.Contains("\x00"+string(env)+"\x00", "\x00"+mark+"\x00") {
				out = append(out, pid)
			}
		}
		return out, true
	}
	raw, err := exec.Command("ps", "-A", "-E", "-ww", "-o", "pid=,command=").Output()
	if err != nil {
		return nil, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		pid, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		if n, err := strconv.Atoi(pid); err == nil && strings.Contains(rest+" ", " "+mark+" ") {
			out = append(out, n)
		}
	}
	return out, true
}

func processesLeft(dir, jobID string, attempt int) string {
	for _, cg := range jobCgroupDirs(sanitizeUnit(jobID), attempt) {
		if cgroupHasProcs(cg) {
			return "processes in " + filepath.Base(cg)
		}
	}
	pids, ok := leftPIDs(dir, jobID, attempt)
	if !ok {
		return "this machine's processes can't be listed"
	}
	if len(pids) > 0 {
		return fmt.Sprintf("%d of its processes (pid %d)", len(pids), pids[0])
	}
	if n := leftNow(dir); n > 0 {
		return fmt.Sprintf("%d of its processes", n)
	}
	return ""
}

// killLeft ends what StopAttempt missed: processes that left the runner's
// tree, or whose runner is gone.
func killLeft(dir, jobID string, attempt int) {
	pids, _ := leftPIDs(dir, jobID, attempt)
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	if len(pids) == 0 {
		return
	}
	time.Sleep(goneGrace)
	pids, _ = leftPIDs(dir, jobID, attempt)
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func containersLeft(dir, jobID string, attempt int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ids, err := docker(ctx, "ps", "-q", "--filter", "label=takt.job="+sanitizeUnit(jobID),
		"--filter", fmt.Sprintf("label=takt.attempt=%d", attempt))
	if err != nil {
		var req ExecRequest
		raw, rerr := os.ReadFile(filepath.Join(dir, "req.json"))
		if rerr == nil && json.Unmarshal(raw, &req) == nil && req.Container == nil {
			return "" // no Docker here, and the job was to use none
		}
		return "its containers can't be listed: " + err.Error()
	}
	if n := len(strings.Fields(ids)); n > 0 {
		return fmt.Sprintf("%d of its containers", n)
	}
	return ""
}
