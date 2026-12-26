package worker

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/sysinstall"
)

// interactiveHost is what applying Interactive mode touches on this machine; tests
// swap it for a fake systemctl and temporary paths.
type interactiveHost struct {
	real        bool // the machine itself: never touched from a test
	systemd     func() bool
	systemctl   func(args ...string) ([]byte, error)
	unitPath    string // takt-containers.slice's unit file
	jobsCgroup  func() string
	setPriority func(pid, nice int) error
	cgroupInfo  func() (driver string, rootless bool)
}

var interactiveEnv = interactiveHost{
	real:    true,
	systemd: hasSystemdUser,
	systemctl: func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	},
	unitPath: containersSliceUnitPath,
	jobsCgroup: func() string {
		uid := os.Getuid()
		return fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/takt.slice/takt-jobs.slice", uid, uid)
	},
	setPriority: func(pid, nice int) error { return syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice) },
	cgroupInfo:  dockerCgroupInfo,
}

func interactiveHostSafe() bool { return !(interactiveEnv.real && testing.Testing()) }

// containersSliceInstalled says whether the one-time setup made
// takt-containers.slice on this machine.
func containersSliceInstalled() bool {
	_, err := os.Stat(interactiveEnv.unitPath)
	return err == nil
}

// containersSliceArgs set takt-containers.slice's weights for this run of
// the system, and systemd-oomd's rule for it (containersSliceOOM), so that
// under memory pressure a container job is killed before any agent
// session. --no-ask-password: without the polkit rule it fails at once
// instead of waiting for a password nobody types.
func containersSliceArgs(weight string) []string {
	return append([]string{"--no-ask-password", "set-property", "--runtime", ContainersSlice, "CPUWeight=" + weight, "IOWeight=" + weight}, containersSliceOOM()...)
}

// applyInteractiveOS lowers, or raises again, the slices every job here runs
// in: takt-jobs.slice (jobs in place and Windows VMs) and, once the
// one-time setup made it, takt-containers.slice. A slice's weight counts
// for everything already in it, so the change reaches running jobs at once.
// The processes of jobs in place are also reniced, best effort.
func applyInteractiveOS(on bool) []string {
	var lines []string
	if interactiveEnv.systemd() {
		w := jobsSliceWeight
		if on {
			w = jobsSliceInteractiveWeight
		}
		if out, err := interactiveEnv.systemctl(interactiveSliceArgs(w)...); err != nil {
			lines = append(lines, fmt.Sprintf("takt-jobs.slice: %v: %s", err, strings.TrimSpace(string(out))))
		} else {
			lines = append(lines, "takt-jobs.slice: CPU and IO weight "+w)
			interactiveSliceMu.Lock()
			interactiveSliceSet = &on
			interactiveSliceMu.Unlock()
		}
		lines = append(lines, reniceJobs(on))
	} else {
		lines = append(lines, setJobsLow(on).lines(on)...)
	}
	if on && containersNeedSetup() {
		lines = append(lines, "container jobs keep their priority until a one-time setup; run there: "+setupInteractiveFix())
	}
	if line := setContainersSlice(on); line != "" {
		lines = append(lines, line)
	}
	return lines
}

// setContainersSlice gives takt-containers.slice Interactive mode's weights or
// the default ones; "" when the machine has no such slice.
func setContainersSlice(on bool) string {
	if !interactiveHostSafe() || !containersSliceInstalled() {
		return ""
	}
	w := containersSliceWeight
	if on {
		w = containersSliceInteractiveWeight
	}
	if out, err := interactiveEnv.systemctl(containersSliceArgs(w)...); err != nil {
		return fmt.Sprintf("%s: %v: %s (is the polkit rule from takt machine setup-interactive in place?)", ContainersSlice, err, strings.TrimSpace(string(out)))
	}
	return ContainersSlice + ": CPU and IO weight " + w
}

// reniceJobs sets every process of the jobs in takt-jobs.slice to nice 19
// (on) or back to 0. Weights are what rank the slices; nice ranks the
// processes inside one job, and some IO schedulers read it. Raising it
// always works; lowering it again needs a privilege (RLIMIT_NICE) most
// users lack, so after Interactive mode is turned off a job that ran through it
// keeps nice 19 inside its own scope, which only weighs its processes
// against each other.
func reniceJobs(on bool) string {
	nice := 0
	if on {
		nice = 19
	}
	var pids []int
	_ = filepath.WalkDir(interactiveEnv.jobsCgroup(), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "cgroup.procs" {
			return nil
		}
		data, _ := os.ReadFile(p)
		for _, f := range strings.Fields(string(data)) {
			if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
				pids = append(pids, pid)
			}
		}
		return nil
	})
	if len(pids) == 0 {
		return "no job processes to renice"
	}
	failed := 0
	for _, pid := range pids {
		if err := interactiveEnv.setPriority(pid, nice); err != nil {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Sprintf("reniced %d of %d job processes to %d (lowering nice needs a privilege; their slice's weight already changed)", len(pids)-failed, len(pids), nice)
	}
	return fmt.Sprintf("reniced %d job processes to %d", len(pids), nice)
}

var (
	cgroupInfoOnce     sync.Once
	cgroupInfoDriver   string
	cgroupInfoRootless bool
)

// dockerCgroupInfo is the Docker daemon's cgroup driver and whether it runs
// rootless, asked once per process.
func dockerCgroupInfo() (string, bool) {
	cgroupInfoOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := docker(ctx, "info", "--format", "{{.CgroupDriver}} {{json .SecurityOptions}}")
		if err != nil {
			return
		}
		cgroupInfoDriver, cgroupInfoRootless = parseCgroupInfo(out)
	})
	return cgroupInfoDriver, cgroupInfoRootless
}

// containerCgroupParent is the cgroup parent job containers start in:
// takt-containers.slice once the one-time setup made it and the daemon can
// use it (rootful, systemd cgroup driver), else "" and Docker's default.
func containerCgroupParent() string {
	if !containersSliceInstalled() {
		return ""
	}
	if driver, rootless := interactiveEnv.cgroupInfo(); driver != "systemd" || rootless {
		return ""
	}
	return ContainersSlice
}

// containersNeedSetup says whether this machine's Docker could start job
// containers in takt-containers.slice but the one-time setup hasn't run.
func containersNeedSetup() bool {
	if containersSliceInstalled() || !interactiveEnv.systemd() {
		return false
	}
	driver, rootless := interactiveEnv.cgroupInfo()
	return driver == "systemd" && !rootless
}

// RunSetupInteractive is `takt machine setup-interactive`: the one-time, root-only
// step that makes takt-containers.slice and the polkit rule that lets the
// Takt user change its weights. Run as another user, it prints the command
// to run instead.
func RunSetupInteractive(args []string) int {
	fs := flag.NewFlagSet("machine setup-interactive", flag.ContinueOnError)
	name := fs.String("user", "", "The user Takt's worker runs as (default: the user who ran sudo)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !interactiveEnv.systemd() {
		fmt.Fprintln(os.Stderr, "takt machine setup-interactive: this machine has no systemd, so there is nothing to set up; Interactive mode keeps its cores and memory free")
		return 1
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "takt machine setup-interactive changes system files; run it once, as root:")
		fmt.Println(setupInteractiveFix())
		return 1
	}
	if *name == "" {
		*name = sysinstall.InvokingUser()
	}
	if *name == "" || *name == "root" {
		fmt.Fprintln(os.Stderr, "takt machine setup-interactive: say which user Takt's worker runs as: --user <name>")
		return 2
	}
	if err := setupInteractive(*name, "/", interactiveEnv.systemctl); err != nil {
		fmt.Fprintln(os.Stderr, "takt machine setup-interactive:", err)
		return 1
	}
	fmt.Printf("takt: container jobs start in %s from now on, and %s may set its weights for Interactive mode\n", ContainersSlice, *name)
	return 0
}

// setupInteractive writes the slice and the polkit rule under root (the file
// system's root; a test passes a temporary one) and starts the slice.
func setupInteractive(username, root string, systemctl func(args ...string) ([]byte, error)) error {
	if !validUser.MatchString(username) {
		return fmt.Errorf("%q isn't a user name", username)
	}
	if root == "/" {
		if _, err := user.Lookup(username); err != nil {
			return fmt.Errorf("no user %s: %w", username, err)
		}
	}
	rules := filepath.Join(root, filepath.Dir(containersPolkitPath))
	if _, err := os.Stat(filepath.Dir(rules)); errors.Is(err, os.ErrNotExist) {
		return errors.New("polkit isn't installed (no /etc/polkit-1): install polkit, then run this again")
	}
	if err := os.MkdirAll(rules, 0o755); err != nil {
		return err
	}
	// The rule first: the slice's unit is what tells the worker the setup ran.
	if err := os.WriteFile(filepath.Join(root, containersPolkitPath), []byte(PolkitRule(username)), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, containersSliceUnitPath), []byte(ContainersSliceUnit()), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"start", ContainersSlice}} {
		if out, err := systemctl(args...); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
