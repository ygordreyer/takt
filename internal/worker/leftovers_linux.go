package worker

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// adopts: a process of the job whose parent ended becomes the runner's
// child, whatever session it made for itself.
const adopts = true

func adoptOrphans() { _ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) }

// collect takes the exit of an adopted process, or it stays a zombie for as
// long as the runner runs.
func collect(pid int) {
	var status syscall.WaitStatus
	_, _ = syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
}

// readProc reads /proc/<pid>/stat: its state, parent, group, and the clock
// tick it started at.
func readProc(pid int) (liveProc, bool) {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	raw, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return liveProc{}, false
	}
	return parseProcStat(pid, string(raw))
}

// parseProcStat reads the fields after the name, which is in brackets and
// may itself hold spaces and brackets.
func parseProcStat(pid int, stat string) (liveProc, bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return liveProc{}, false
	}
	f := strings.Fields(stat[i+1:]) // from field 3, the state
	if len(f) < 20 {
		return liveProc{}, false
	}
	ppid, _ := strconv.Atoi(f[1])
	pgid, _ := strconv.Atoi(f[2])
	start, err := strconv.ParseInt(f[19], 10, 64)
	return liveProc{
		procID: procID{pid: pid, start: start}, ppid: ppid, pgid: pgid,
		ended: f[0] == "Z" || f[0] == "X",
	}, err == nil
}

func readProcs() map[int]liveProc {
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	out := make(map[int]liveProc, len(dirs))
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		if p, ok := readProc(pid); ok {
			out[pid] = p
		}
	}
	return out
}

func sessionOf(pid int) (int, bool) {
	sid, err := unix.Getsid(pid)
	return sid, err == nil
}

// markOf returns pid's mark, "" without one. It wipes the rest of the
// environment, which is the process's own business.
func markOf(pid int) string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return "" // another user's
	}
	defer clear(raw)
	mark := ""
	for entry := range bytes.SplitSeq(raw, []byte{0}) {
		if v, ok := bytes.CutPrefix(entry, []byte(jobMarkEnv+"=")); ok {
			mark = string(v)
		}
	}
	return mark
}

func hasMark(pid int, mark string) bool { return markOf(pid) == mark }

// markedOther says that pid is another job's.
func markedOther(pid int, mark string) bool {
	m := markOf(pid)
	return m != "" && m != mark
}

// waitExited returns once pid, a child, has ended. It leaves collecting it
// to cmd.Wait.
func waitExited(pid int) {
	for {
		err := unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return // ended, or collected already (ECHILD)
		}
	}
}

// follow keeps the record current for a stop that finds the runner gone.
// The runner itself needs none of it: it adopts the job's orphans.
func (j *leftovers) follow() (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		wait := time.Second
		for {
			select {
			case <-quit:
				return
			case <-time.After(wait):
				j.look(false)
				wait = 10 * time.Second
				j.mu.Lock()
				if j.size > 1<<20 {
					j.rewriteRecord()
				}
				j.mu.Unlock()
			}
		}
	}()
	return func() { close(quit); <-done }
}
