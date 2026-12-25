package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/install"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/selfupdate"
	"takt.now/takt/internal/sysinstall"
	"takt.now/takt/internal/worker"
)

// The installer run again where Takt runs already updates it in place: the
// new build goes where the services run, they restart, and the fleet's
// config stays as it is.

// installed is the Takt install already here.
type installed struct {
	system      bool   // for the whole machine (sysinstall)
	coordinator bool   // it runs the fleet's coordinator
	worker      bool   // its worker has joined a fleet
	name        string // the machine's name in the fleet
}

// findInstalled says what Takt runs here already; ok is false where it
// runs nothing yet.
func findInstalled(stateDir string) (in installed, ok bool) {
	if sys, sysOK := paths.SystemInstall(); sysOK {
		in.system = true
		in.coordinator = hasSystemCoordinator(sys)
		_, err := os.Stat(filepath.Join(sys.State, "worker.json"))
		in.worker = err == nil
	} else {
		in.coordinator = coordinatorRuns(stateDir)
		_, err := os.Stat(worker.LinkConfigPath())
		in.worker = err == nil
	}
	if !in.system && !in.coordinator && !in.worker {
		return in, false
	}
	in.name = joinedName(worker.DefaultMachineName())
	return in, true
}

// hasSystemCoordinator says whether a system install runs a coordinator.
func hasSystemCoordinator(sys paths.System) bool {
	switch runtime.GOOS {
	case "linux":
		_, err := os.Stat("/etc/systemd/system/takt.service")
		return err == nil
	case "darwin":
		_, err := os.Stat(sysinstall.DaemonPlistPath(sysinstall.CoordinatorLabel))
		return err == nil
	}
	return coordinatorRuns(sys.State)
}

// programVersion is the version prog says it is, "" when it can't say.
func programVersion(prog string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, prog, "version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// coordinatorVersion is the version the fleet's coordinator runs, "" when
// it doesn't answer: the one on stateDir's socket, or with stateDir "" the
// one this machine's worker joined.
func coordinatorVersion(stateDir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c := coord.NewClient(stateDir)
	if _, err := c.Status(ctx); err != nil {
		return ""
	}
	v, _ := c.CoordinatorVersion()
	return v
}

// restarting says what an update restarts, and what becomes of the jobs
// running here meanwhile.
func restarting(from, to string, in installed) string {
	what := "its worker"
	switch {
	case in.coordinator && in.worker:
		what = "its coordinator and worker"
	case in.coordinator:
		what = "its coordinator"
	}
	return fmt.Sprintf("Updating Takt %s on %s. This restarts %s: jobs running here keep running and reconnect, and any still away after two minutes go back to the queue and run elsewhere.", fromTo(from, to), in.name, what)
}

func fromTo(from, to string) string {
	if from == "" || from == to {
		return "to " + to
	}
	return from + " → " + to
}

// updated is what the installer says once the update is done. A worker
// runs its coordinator's build, so on a machine without the coordinator it
// says when the coordinator runs another (coordVersion, "" if unknown).
func updated(from, to string, in installed, coordVersion string) string {
	line := fmt.Sprintf("Updated Takt %s on %s.", fromTo(from, to), in.name)
	switch {
	case in.coordinator:
		line += " Workers on other machines follow within a minute."
	case coordVersion != "" && coordVersion != to:
		line += fmt.Sprintf(" Its worker runs its coordinator's version, %s, again within a minute: run the installer on the coordinator to update the whole fleet.", coordVersion)
	}
	return line
}

// update is the installer run again where Takt runs already. from is the
// version the installer replaced (install.sh passes it), "" if it didn't
// say.
func (w *wizard) update(in installed, from string) {
	if selfupdate.Off() {
		w.say("takt: %v: nothing changed", selfupdate.ErrOff)
		return
	}
	if in.system {
		w.updateSystem(in)
		return
	}
	stateDir := coord.DefaultStateDir()
	if from == "" && in.coordinator {
		from = coordinatorVersion(stateDir)
	}
	to := model.BuildVersion
	if from == to {
		w.say("Takt %s runs on %s already: nothing to update.", to, in.name)
		return
	}
	w.say("%s", restarting(from, to, in))
	if runtime.GOOS == "windows" {
		w.restartWindowsTasks(in)
	} else {
		for _, err := range restartUserServices(in) {
			w.say("takt: %v", err)
		}
	}
	coordV := ""
	if !in.coordinator {
		coordV = coordinatorVersion("") // the coordinator it joined, over its link
	}
	w.say("%s", updated(from, to, in, coordV))
}

// updateSystem updates a whole-machine install: as root here, or through
// an administrator (sudo, or on Windows the installer's PowerShell).
func (w *wizard) updateSystem(in installed) {
	sys, _ := paths.SystemInstall()
	if runtime.GOOS == "windows" {
		from := programVersion(sys.Program())
		to := model.BuildVersion
		if from == to {
			w.say("Takt %s runs on %s already: nothing to update.", to, in.name)
			return
		}
		w.say("%s", restarting(from, to, in))
		exe, _ := os.Executable()
		line := install.WindowsSystemSetupLine(exe, to, windowsMe())
		if !in.coordinator {
			line = install.WindowsSystemWorkerLine(exe, to, windowsMe())
		}
		w.writeSystemScript(line + systemAccountArg())
		w.say("%s", updated(from, to, in, ""))
		return
	}
	if os.Geteuid() == 0 {
		systemUpdate(w.out)
		return
	}
	if v := programVersion(sys.Program()); v == model.BuildVersion {
		w.say("Takt %s runs on %s already: nothing to update.", v, in.name)
		return
	}
	if _, err := exec.LookPath("sudo"); err != nil {
		w.say("takt: Takt runs for the whole machine here: run sudo takt system update as root to update it")
		return
	}
	w.say("takt: Takt runs for the whole machine here; asking for an administrator (sudo) to update it")
	asAdmin([]string{"system", "update"})
}

// systemUpdate is `takt system update`, as root: the running build
// replaces the whole-machine install's, which keeps its config and role,
// and its services restart.
func systemUpdate(out io.Writer) {
	if selfupdate.Off() {
		fatal(selfupdate.ErrOff)
	}
	sys, ok := paths.SystemInstall()
	if !ok {
		fatal(fmt.Errorf("Takt isn't installed for the whole machine here: the installer sets it up"))
	}
	in, _ := findInstalled(sys.State)
	from := programVersion(sys.Program())
	to := model.BuildVersion
	exe, _ := os.Executable()
	// The package's program (a package upgrade runs this from its script):
	// it is already where the services run, which still run the build
	// before it, and the install may still have a copy of its own to drop.
	_, packaged := selfupdate.PackagedProgram(exe)
	if from == to && !packaged {
		fmt.Fprintf(out, "Takt %s runs on %s already: nothing to update.\n", to, in.name)
		return
	}
	if packaged && sys.Packaged != "" {
		from = "" // sys.Program() is this very program
	}
	fmt.Fprintln(out, restarting(from, to, in))
	_, res, err := sysinstall.Install(sysinstall.Options{Exe: exe, Out: out})
	if err != nil {
		fatal(err)
	}
	for _, n := range res.Notes {
		fmt.Fprintln(out, "takt: note: "+n)
	}
	repairSystem(sys, out) // the container slice and its rule, which Install leaves to setup
	coordV := ""
	if !in.coordinator {
		coordV = coordinatorVersion("") // the coordinator it joined, over its link
	}
	fmt.Fprintln(out, updated(from, to, in, coordV))
}

// serviceCommand runs a service manager's command; tests replace it.
var serviceCommand = func(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// restartUserServices restarts a per-user install's services, which run
// the program the installer just replaced, and returns what failed.
func restartUserServices(in installed) []error {
	var cmds [][]string
	switch runtime.GOOS {
	case "linux":
		if in.coordinator {
			cmds = append(cmds, []string{"systemctl", "--user", "restart", "takt.service"})
		}
		if in.worker {
			cmds = append(cmds, []string{"systemctl", "--user", "restart", "takt-worker.service"})
		}
	case "darwin":
		domain := fmt.Sprintf("gui/%d/", os.Getuid())
		if in.coordinator {
			cmds = append(cmds, []string{"launchctl", "kickstart", "-k", domain + "now.takt.coordinator"})
		}
		if in.worker {
			cmds = append(cmds, []string{"launchctl", "kickstart", "-k", domain + "now.takt.worker"})
		}
	}
	var errs []error
	for _, c := range cmds {
		if err := serviceCommand(c[0], c[1:]...); err != nil {
			errs = append(errs, fmt.Errorf("couldn't restart it (%v): restart Takt's services, or log out and in again", err))
		}
	}
	return errs
}

// restartWindowsTasks has the installer restart a per-user install's
// Scheduled Tasks. The worker's task runs the build an earlier update
// named current, so that name goes first: it runs the installed takt.exe.
func (w *wizard) restartWindowsTasks(in installed) {
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(filepath.Join(filepath.Dir(exe), "current"))
	}
	var lines []string
	for _, t := range []struct {
		name string
		on   bool
	}{{"takt-coordinator", in.coordinator}, {"takt-worker", in.worker}} {
		if t.on {
			lines = append(lines, fmt.Sprintf("Stop-ScheduledTask -TaskName '%[1]s' -ErrorAction SilentlyContinue; Start-ScheduledTask -TaskName '%[1]s'", t.name))
		}
	}
	if len(lines) == 0 {
		return
	}
	cmd := strings.Join(lines, "; ")
	if w.script == "" {
		w.say("\nIn PowerShell, run:\n\n  %s\n", cmd)
		return
	}
	f, err := os.OpenFile(w.script, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(cmd + "\n")
}
