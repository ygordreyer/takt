//go:build !windows

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/systemdrun"
)

// background describes a process the worker starts apart from itself, so
// it outlives the worker: a job's runner, an image push, a Windows image
// build, libvirt.
type background struct {
	unit        string   // the systemd unit's name
	slice       string   // takt.slice, or takt-jobs.slice for work that yields to jobs' rules
	description string   // what systemctl shows
	maxSec      int      // RuntimeMaxSec, or 0 for no limit
	env         []string // NAME=VALUE for it alone
	log         string   // where its output goes without systemd ("": the worker's own log)
}

// backgroundBus is the user bus startBackground hands work to the user
// manager over, "" for none; tests replace it.
var backgroundBus = func() string {
	if !hasSystemdUser() {
		return ""
	}
	return userBusPath(os.Getenv, os.Getuid())
}

// runSystemdRun runs systemd-run with env and args; tests replace it.
var runSystemdRun = func(env, args []string) ([]byte, error) {
	cmd := exec.Command("systemd-run", args...)
	cmd.Env = env
	return cmd.CombinedOutput()
}

// startBackground starts argv as b: a transient systemd user unit where
// there is a user manager (its output goes to the journal), else a session
// of its own. It returns the process's pid when it started one itself.
// When systemd-run can't reach the user manager after all ("Failed to
// connect to bus: No medium found" from a runner with no login session,
// as in the Linux VM on a Mac), it starts the process itself as well,
// rather than leave the work for another machine to do again.
func startBackground(b background, argv ...string) (pid int, err error) {
	if bus := backgroundBus(); bus != "" {
		args := []string{"--user", "--quiet", "--collect", "--unit=" + b.unit, "--slice=" + b.slice, "--description=" + b.description}
		if b.maxSec > 0 {
			args = append(args, fmt.Sprintf("--property=RuntimeMaxSec=%d", b.maxSec))
		}
		// The unit starts from the user manager's environment, not ours:
		// carry Takt's own settings over (a second coordinator's, say).
		env := append(paths.Overrides(), b.env...)
		for _, k := range []string{"HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "TAKT_LINUX_NATIVE", "TAKT_MXC", JobWrapperEnv} {
			if v, ok := os.LookupEnv(k); ok {
				env = append(env, k+"="+v)
			}
		}
		for _, kv := range env {
			args = append(args, "--setenv="+kv)
		}
		for _, name := range ownerEnv() {
			args = append(args, "--setenv="+name) // systemd-run has the value from us
		}
		// Its words reach the program as written: the manager expands "$"
		// in a service's command line unless told not to (systemdrun).
		flags, words := systemdrun.Service(argv)
		args = append(append(append(args, flags...), "--"), words...)
		out, err := runSystemdRun(withUserBus(os.Environ(), bus), args)
		if err == nil {
			return 0, nil
		}
		if !busUnreachable(string(out)) {
			return 0, fmt.Errorf("systemd-run %s: %w (%s)", b.unit, err, strings.TrimSpace(string(out)))
		}
	}
	out, done, err := backgroundLog(b.log)
	if err != nil {
		return 0, err
	}
	defer done()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Env = append(os.Environ(), b.env...)
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", b.unit, err)
	}
	pid = cmd.Process.Pid
	// Reap it when it ends: a zombie still answers kill(pid, 0), so a stop
	// would wait out all of StopGrace for a runner that had already ended
	// (and isDetachedRunnerAlive would call it alive). If the worker ends
	// first, init reaps it.
	go func() { _ = cmd.Wait() }()
	return pid, nil
}

// withUserBus is env with the way to the user bus at bus that systemd-run
// --user needs: it looks for the bus in DBUS_SESSION_BUS_ADDRESS or
// XDG_RUNTIME_DIR, and with neither set fails with "No medium found" even
// when the socket is there (a runner started without a login session).
func withUserBus(env []string, bus string) []string {
	has := func(k string) bool {
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, k+"="); ok && v != "" {
				return true
			}
		}
		return false
	}
	out := append([]string(nil), env...)
	if !has("DBUS_SESSION_BUS_ADDRESS") {
		out = append(out, "DBUS_SESSION_BUS_ADDRESS=unix:path="+bus)
	}
	if !has("XDG_RUNTIME_DIR") {
		out = append(out, "XDG_RUNTIME_DIR="+filepath.Dir(bus))
	}
	return out
}

// busUnreachable says whether systemd-run's output says it couldn't reach
// the user manager at all, so it started nothing.
func busUnreachable(out string) bool {
	return strings.Contains(out, "Failed to connect to bus") ||
		strings.Contains(out, "Failed to connect to user scope bus") ||
		strings.Contains(out, "No medium found")
}

// detachProcess starts cmd in a session of its own, so it outlives the worker.
func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// backgroundLog opens what a process startBackground starts itself writes
// to: the file at path, or this worker's own log. Only a file: a process
// that outlives the worker must not hold its terminal or a pipe open.
// done closes it here once the process has it.
func backgroundLog(path string) (out *os.File, done func(), err error) {
	if path == "" {
		path = os.DevNull
		if st, err := os.Stderr.Stat(); err == nil && st.Mode().IsRegular() {
			return os.Stderr, func() {}, nil
		}
	}
	out, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	return out, func() { _ = out.Close() }, nil
}
