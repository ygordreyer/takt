package worker

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/systemdrun"
)

// Interactive mode, live: someone presses Interactive on the dashboard, plays a
// game, presses it again and lets the machine rip. The coordinator tells
// the machine's worker at once (`takt worker interactive on|off`), and the
// worker turns the weights of the slices its jobs run in down to 1 or back
// up, so jobs already running yield or stop yielding without a restart.
//
// Jobs in place and Windows VMs run in the user's takt-jobs.slice, which
// the worker changes itself. Docker puts containers in its own cgroup under
// system.slice, level with the person's session, so a one-time privileged
// setup (`takt machine setup-interactive`) adds a system slice of Takt's own,
// takt-containers.slice, and a polkit rule that lets this user change that
// slice's weights, and nothing else, without a password. Job containers
// then start in it, and Interactive mode lowers it like takt-jobs.slice.

// ContainersSlice is the system slice job containers run in once the
// one-time setup made it.
const ContainersSlice = "takt-containers.slice"

// Where the one-time setup writes its two files.
const (
	containersSliceUnitPath = "/etc/systemd/system/" + ContainersSlice
	containersPolkitPath    = "/etc/polkit-1/rules.d/50-takt-containers.rules"
)

// takt-containers.slice's weights: systemd's default, level with the
// person's session as containers were under system.slice, and in Interactive
// mode the lowest.
const (
	containersSliceWeight            = "100"
	containersSliceInteractiveWeight = "1"
)

// systemdVersion is this machine's systemd version (0 when unknown); tests
// replace it.
var systemdVersion = systemdrun.Version

// containersSliceOOM is systemd-oomd's rule for takt-containers.slice, the
// same as the jobs' slice in a person's user manager (takt protect): under
// memory pressure the container job stalling most is killed, never an agent
// session. The unit file carries it, and the worker sets it again at start
// on machines set up before it existed. The duration only where this
// machine's systemd knows it.
func containersSliceOOM() []string {
	props := []string{"ManagedOOMMemoryPressure=kill", "ManagedOOMMemoryPressureLimit=60%"}
	if systemdrun.TakesOOMDuration(systemdVersion()) {
		props = append(props, "ManagedOOMMemoryPressureDurationSec=20s")
	}
	return props
}

// ContainersSliceUnit is takt-containers.slice's unit file, for this
// machine's systemd.
func ContainersSliceUnit() string {
	return `[Unit]
Description=Takt's container jobs
Before=slices.target

# Written by takt machine setup-interactive. Takt starts its job containers in
# this slice (docker --cgroup-parent), and Interactive mode sets its CPU and IO
# weights to 1 at runtime (systemctl set-property --runtime), so containers
# yield to the person at the machine; out of Interactive mode they are back to
# systemd's default, as under system.slice.
[Slice]
CPUAccounting=true
IOAccounting=true
MemoryAccounting=true
CPUWeight=` + containersSliceWeight + `
IOWeight=` + containersSliceWeight + `
` + strings.Join(containersSliceOOM(), "\n") + `
`
}

// PolkitRule lets user change takt-containers.slice's properties (its
// weights, for Interactive mode) without a password, and stop the empty
// slice each --here job's containers ran in (takt-containers-<attempt>.slice,
// which Docker leaves behind): only the set-property verb of systemd's
// manage-units action on that one unit, and the stop verb on those.
func PolkitRule(username string) string {
	return fmt.Sprintf(`// Written by takt machine setup-interactive: lets %[1]s change the CPU and IO
// weights of %[2]s (Takt's Interactive mode), and stop the slices in it that
// a job's containers ran in, and nothing else, without a password.
polkit.addRule(function(action, subject) {
    if (action.id == "org.freedesktop.systemd1.manage-units") {
        var unit = action.lookup("unit"), verb = action.lookup("verb");
        if (subject.user == "%[1]s" && unit == "%[2]s" && verb == "set-property") {
            return polkit.Result.YES;
        }
        // The people of a system install run jobs without a coordinator
        // as themselves: their group is the account's.
        if ((subject.user == "%[1]s" || subject.isInGroup("%[1]s")) &&
            /^%[3]s-[A-Za-z0-9_.]+\.slice$/.test(unit) && verb == "stop") {
            return polkit.Result.YES;
        }
    }
});
`, username, ContainersSlice, strings.TrimSuffix(ContainersSlice, ".slice"))
}

// validUser is what a Linux user name may be, so it can sit in the rule's
// JavaScript string and in a command line as it is.
var validUser = regexp.MustCompile(`^[a-z_][a-z0-9_.-]*\$?$`)

// SetupInteractiveCommand is the one-time command, run as root, that puts this
// machine's containers in takt-containers.slice.
func SetupInteractiveCommand(exe, username string) string {
	return fmt.Sprintf("sudo %s machine setup-interactive --user %s", exe, username)
}

// setupInteractiveFix is SetupInteractiveCommand for this process's binary and user.
func setupInteractiveFix() string {
	exe, err := os.Executable()
	if err != nil {
		exe = "takt"
	} else if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	name := "$USER"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return SetupInteractiveCommand(exe, name)
}

// ContainersSetupHint is the line `takt setup` and `takt worker join` print
// on a Linux machine whose containers can't yield in Interactive mode until the
// one-time setup runs, or "".
func ContainersSetupHint() string {
	if !containersNeedSetup() || nobodyAtItNow() {
		return ""
	}
	return "takt: so container jobs yield to whoever uses this machine in Interactive mode, run this once:\n  " + setupInteractiveFix()
}

// containersInteractiveNote is the readiness note of a Linux machine whose
// containers can't yield in Interactive mode: Docker runs them under
// system.slice until the one-time setup made takt-containers.slice. It
// blocks nothing: the machine takes every job as before.
func containersInteractiveNote(d *model.DockerEngine, systemd, installed bool, fix string) (model.ReadyItem, bool) {
	if d == nil || !systemd || d.Rootless || d.CgroupDriver == "" {
		return model.ReadyItem{}, false
	}
	if d.CgroupDriver != "systemd" {
		return model.ReadyItem{
			What: "Interactive", Info: true,
			Detail: "Docker uses the " + d.CgroupDriver + " cgroup driver, so container jobs stay in Docker's own cgroup and don't yield to the person at this machine in Interactive mode; jobs in place and VMs do",
		}, true
	}
	if installed {
		return model.ReadyItem{}, false
	}
	return model.ReadyItem{
		What: "Interactive", Info: true,
		Detail: "container jobs don't yield to the person at this machine in Interactive mode until a one-time setup puts them in " + ContainersSlice + "; jobs in place and VMs already do",
		Fix:    fix,
	}, true
}

// parseCgroupInfo reads `docker info --format '{{.CgroupDriver}} {{json
// .SecurityOptions}}'`: the driver, and whether the daemon is rootless.
func parseCgroupInfo(out string) (driver string, rootless bool) {
	driver, opts, _ := strings.Cut(strings.TrimRight(out, "\n"), " ")
	return driver, strings.Contains(opts, "rootless")
}

// interactiveStatePath is where the worker keeps the Interactive mode it last
// applied, to apply it again when it starts (runtime weights are gone after
// a reboot).
var interactiveStatePath = func() string {
	return filepath.Join(filepath.Dir(linkConfigPath()), "interactive")
}

func saveInteractiveState(on bool, keepMB int) error {
	state := "off"
	if on {
		state = "on"
	}
	if keepMB > 0 {
		state += " " + strconv.Itoa(keepMB)
	}
	p := interactiveStatePath()
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".interactive-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(state + "\n")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

// storedInteractive is the Interactive mode this machine last applied; ok is false
// when it never applied one.
func storedInteractive() (on bool, keepMB int, ok bool) {
	data, err := os.ReadFile(interactiveStatePath())
	if err != nil {
		return false, 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 || len(fields) > 2 || (fields[0] != "on" && fields[0] != "off") {
		return false, 0, false
	}
	if len(fields) == 2 {
		keepMB, err = strconv.Atoi(fields[1])
		if err != nil || keepMB < 0 {
			return false, 0, false
		}
	}
	return fields[0] == "on", keepMB, true
}

func withStoredInteractive(m model.Machine) model.Machine {
	if on, keepMB, ok := storedInteractive(); ok {
		m.Interactive, m.InteractiveKeepMemMB = &on, keepMB
	}
	return m
}

// ApplyInteractive puts this machine's job slices in Interactive mode (on) or takes
// them out of it, at once and for the jobs already running, and remembers
// it for the next start. It is best effort: each line says what it did or
// why a part didn't apply.
func ApplyInteractive(on bool, keepMB int) []string {
	if !interactiveHostSafe() {
		return nil // tests never change the host's slices
	}
	// Saved first: a job that starts meanwhile goes by it (startLow).
	saved := saveInteractiveState(on, keepMB)
	lines := applyInteractiveOS(on)
	if saved != nil {
		lines = append(lines, "couldn't keep Interactive settings: "+saved.Error())
	}
	return lines
}

// reapplyStoredInteractive applies the Interactive mode this machine last applied,
// when its worker starts: runtime weights don't survive a reboot, and the
// coordinator may not be reachable yet. The coordinator sends its own
// setting again once the worker connects.
func reapplyStoredInteractive() {
	if on, keepMB, ok := storedInteractive(); ok {
		for _, l := range ApplyInteractive(on, keepMB) {
			fmt.Fprintln(os.Stderr, "takt worker: Interactive mode:", l)
		}
	}
}
