//go:build !windows

package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/systemdrun"
)

func probeMemory() (totalMB, availMB int, psi float64) {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/meminfo"); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				fields := strings.Fields(line)
				if len(fields) < 2 {
					continue
				}
				kb, _ := strconv.Atoi(fields[1])
				switch fields[0] {
				case "MemTotal:":
					totalMB = kb / 1024
				case "MemAvailable:":
					availMB = kb / 1024
				}
			}
		}
		if data, err := os.ReadFile("/proc/pressure/memory"); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "some ") {
					for _, tok := range strings.Fields(line) {
						if strings.HasPrefix(tok, "avg10=") {
							psi, _ = strconv.ParseFloat(strings.TrimPrefix(tok, "avg10="), 64)
						}
					}
				}
			}
		}
		return
	}
	if runtime.GOOS == "darwin" {
		if b, ok := sysctlMemSize(); ok {
			totalMB = int(b / (1024 * 1024))
		}
		if out, err := output("vm_stat"); err == nil {
			var pageSize, free, inactive, spec, purge int64
			for _, line := range strings.Split(string(out), "\n") {
				if strings.Contains(line, "page size of") {
					fields := strings.Fields(line)
					for i, f := range fields {
						if f == "of" && i+1 < len(fields) {
							pageSize, _ = strconv.ParseInt(strings.Trim(fields[i+1], ".()"), 10, 64)
						}
					}
				}
				parsePages := func(prefix string) int64 {
					if !strings.HasPrefix(line, prefix) {
						return 0
					}
					v := strings.TrimRight(strings.TrimSpace(strings.TrimPrefix(line, prefix)), ".")
					n, _ := strconv.ParseInt(v, 10, 64)
					return n
				}
				free += parsePages("Pages free:")
				inactive += parsePages("Pages inactive:")
				spec += parsePages("Pages speculative:")
				purge += parsePages("Pages purgeable:")
			}
			if pageSize > 0 {
				availMB = int(((free + inactive + spec + purge) * pageSize) / (1024 * 1024))
			}
		}
		// macOS memory_pressure accounts for reclaimable file-backed cache like the kernel does.
		if totalMB > 0 {
			if out, err := output("memory_pressure"); err == nil {
				if pct := parseDarwinMemoryPressurePct(string(out)); pct > 0 {
					mpAvail := totalMB * pct / 100
					if mpAvail > availMB {
						availMB = mpAvail
					}
				}
			}
		}
	}
	return
}

// machineMemPressure is the memory pressure admission goes by (outside
// Takt's jobs and the agent sessions stalled at their own cap), the jobs'
// own, and those sessions, from the host's PSI.
func machineMemPressure(host float64) (outside, jobs float64, sessions []model.SessionPressure, byJob map[string]float64) {
	sessions, dirs := sessionsAtCap(cgroupRoot, "/proc")
	outside, jobs, _ = splitMemPressure(cgroupRoot, host, dirs...)
	return outside, jobs, sessions, jobsMemPressure(jobCgroupsByName(cgroupRoot))
}

func parseDarwinMemoryPressurePct(out string) int {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "System-wide memory free percentage:") {
			parts := strings.Split(line, ":")
			if len(parts) == 2 {
				s := strings.TrimSuffix(strings.TrimSpace(parts[1]), "%")
				if pct, err := strconv.Atoi(s); err == nil && pct >= 0 && pct <= 100 {
					return pct
				}
			}
		}
	}
	return 0
}

// probeFeatures lists what jobs can ask for here beyond the image: the OS,
// the architecture, and the VMs this machine runs jobs in. Tools come from
// each job's image, so the host's own are never features.
func probeFeatures() []string {
	feats := []string{runtime.GOOS, runtime.GOARCH}
	if unix.Access("/dev/kvm", unix.W_OK) == nil {
		feats = append(feats, "kvm")
	}
	if linuxNativeEnabled() {
		feats = append(feats, "linux-native")
	}
	if nativeMacSupported() {
		feats = append(feats, "macos-native-supported")
	}
	native := nativeMacEnabled()
	if native {
		feats = append(feats, "macos-native")
	}
	if native || macSandboxEnabled() {
		feats = append(feats, "macos")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Do not launch xcrun on a stock Mac, where it may open an installer.
		if path, err := developerToolOutput(ctx, "/usr/bin/xcode-select", "-p"); err == nil && fullXcodeAt(strings.TrimSpace(string(path))) {
			feats = append(feats, "xcode")
			if devices, err := developerToolOutput(ctx, "/usr/bin/xcrun", "simctl", "list", "devices", "available"); err == nil && strings.Contains(string(devices), "-- iOS ") {
				feats = append(feats, "ios-simulator")
			}
		}
	}
	if macOSVMsOn() && macVMReady() {
		feats = append(feats, "macos-vm", "macos-vm-xcode")
	}
	if windowsVMReady() {
		// Windows jobs run in fresh VMs here, from a project's own image when
		// its takt.yml declares one (this build's way of building it).
		feats = append(feats, "windows", "windows-vm", model.WindowsSetupFeature)
	}
	return feats
}

func fullXcodeAt(dir string) bool {
	if dir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, "usr", "bin", "xcodebuild"))
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0
}

// xcrun can leave an Xcode license check holding its output pipes open.
// Bound both the process group and the wait for inherited descriptors.
func developerToolOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd.Output()
}

func nativeMacSupported() bool {
	_, system := paths.SystemInstall()
	return runtime.GOOS == "darwin" && !system && os.Geteuid() != 0
}

func nativeMacEnabled() bool {
	return nativeMacSupported() && readCapabilities().MacOSVMs == nil
}

// A VM-enabled Mac may also offer MXC without offering bare host jobs.
func macSandboxEnabled() bool {
	if !nativeMacSupported() || !mxcConfigured() {
		return false
	}
	setting := readCapabilities().MacOSVMs
	return setting == nil || *setting
}

func hasSystemdUser() bool {
	if runtime.GOOS != "linux" || paths.Standalone() != "" { // a standalone worker leaves systemd alone
		return false
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return false
	}
	_, err := os.Stat("/run/systemd/system")
	return err == nil
}

// userBusPath is the user manager's bus socket this process would use, or
// "" when there is none: a process with no login session (a job's runner
// in the Mac's Linux VM, which tart exec starts for a system install) has
// systemd but no user bus, and must not depend on one.
func userBusPath(getenv func(string) string, uid int) string {
	var candidates []string
	if a := getenv("DBUS_SESSION_BUS_ADDRESS"); strings.HasPrefix(a, "unix:path=") {
		p := strings.TrimPrefix(a, "unix:path=")
		if i := strings.IndexByte(p, ','); i >= 0 {
			p = p[:i]
		}
		candidates = append(candidates, p)
	}
	if rt := getenv("XDG_RUNTIME_DIR"); rt != "" {
		candidates = append(candidates, filepath.Join(rt, "bus"))
	}
	candidates = append(candidates, fmt.Sprintf("/run/user/%d/bus", uid))
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && st.Mode()&os.ModeSocket != 0 {
			return p
		}
	}
	return ""
}

func (req ExecRequest) processArgs() []string {
	wrapper := append(append([]string(nil), req.startWith...), req.wrapper...)
	if req.sandboxHelper != "" {
		return append(wrapper, req.sandboxHelper)
	}
	return append(wrapper, shellArgv(req.Command, req.runAs, req.WorkDir, req.session)...)
}

// scopeArgs are systemd-run's arguments to run req's command in a scope of
// its own in takt-jobs.slice: its CPU weight from its cores and priority,
// capped at its memory. The weight only ranks it against the other jobs;
// Interactive mode lowers takt-jobs.slice itself, live, so the person at the
// machine comes first and comes first no longer as soon as someone says so.
// A job started in Interactive mode also runs at nice 19 (a scope takes no
// Nice=, so under nice), as the worker renices running jobs when Interactive
// mode turns on.
func scopeArgs(req ExecRequest, unit string) []string {
	weight := req.Cores * 100
	if weight < 50 {
		weight = 100
	}
	if req.Priority <= model.PriorityExplore {
		weight = 25
	}
	args := []string{
		"--user", "--scope", "--quiet", "--collect",
		"--slice=takt-jobs.slice",
		"--unit=" + unit,
		"-p", fmt.Sprintf("CPUWeight=%d", weight),
	}
	// Stopping it (takt cancel) sends its processes TERM and kills what
	// is left StopGrace later, not systemd's 90 seconds.
	if systemdVersion() >= 247 {
		args = append(args, "-p", fmt.Sprintf("TimeoutStopSec=%ds", int(StopGrace/time.Second)))
	}
	if req.MemMB > 0 {
		// No swap beyond the cap, as a container job's --memory-swap equal
		// to --memory: swap here is often zram, RAM by another name, and a
		// job allowed as much swap as its cap could hold twice what it asked.
		args = append(args, "-p", fmt.Sprintf("MemoryMax=%dM", jobMemLimitMB(req.MemMB, false)), "-p", "MemorySwapMax=0")
		// At its cap the kernel kills the whole scope at once
		// (OOMPolicy=kill sets its memory.oom.group), rather than one
		// process at a time while the job's runner starts new ones: a
		// browser suite at its cap had hundreds killed in seconds. Takt
		// reports it as a cap hit (settleOOMKills). Scopes take it from
		// 253; on older systemd Exec sets memory.oom.group itself.
		if systemdVersion() >= 253 {
			args = append(args, "-p", "OOMPolicy=kill")
		}
	}
	var argv []string
	if req.Interactive {
		argv = append(argv, "nice", "-n", "19")
	}
	argv = append(argv, req.processArgs()...)
	// The job's words reach its shell as written, "$" and all (systemdrun).
	flags, argv := systemdrun.Scope(argv)
	args = append(args, flags...)
	return append(append(args, "--"), argv...)
}

// plainProcessNote is what a job run as a plain process says first: on a
// Linux machine without a systemd user session, that its memory cap is
// Takt's own. On a Mac that is how every --here job runs, and systemd
// means nothing there, so it says nothing.
func plainProcessNote(goos string, memMB int) string {
	if goos != "linux" || memMB <= 0 {
		return ""
	}
	return fmt.Sprintf("takt: running here as a plain process (no systemd user session on this machine); Takt stops its processes at its %s memory cap", formatMemCap(memMB))
}

// hostJobEnv is the environment a job run on this machine itself starts
// from, before what it brings.
func hostJobEnv() []string {
	env := jobBaseEnv(os.Environ())
	// The runner's environment is the service manager's, which may lack the
	// user's own tool directories; a job here finds what the user's shell does.
	if home, err := os.UserHomeDir(); err == nil {
		var present []string
		for _, d := range []string{
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".nix-profile", "bin"),
			"/usr/local/bin",
			"/nix/var/nix/profiles/default/bin",
		} {
			if st, err := os.Stat(d); err == nil && st.IsDir() {
				present = append(present, d)
			}
		}
		if len(present) > 0 {
			env = append(env, "PATH="+strings.Join(present, ":")+":"+os.Getenv("PATH"))
		}
	}
	return env
}

// Exec runs a command in place, in one systemd scope capped at req.MemMB:
// a --here job, or `takt run` while the coordinator is down. Where there
// is no systemd user session (a Mac, a container) it runs as a process
// group of its own, below the machine's own apps, and the worker stops its
// processes at its memory cap itself (treecap.go).
func Exec(ctx context.Context, req ExecRequest, out io.Writer) (result ExecResult) {
	scoped := systemdScopes()
	// limitMB is the memory the job is stopped at: its size, or more under
	// the jobs' shared budget (jobMemLimitMB), where a scope enforces it.
	limitMB := req.MemMB
	if scoped {
		limitMB = jobMemLimitMB(req.MemMB, false)
	} else if req.MemLimitMB > 0 {
		limitMB = req.MemLimitMB
	}
	jobOut := shareWriter(joblog.Own(out)) // the OOM watch writes to it too
	out = joblog.WithOwn(out, jobOut)
	if req.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer cancel()
	}

	unit := "takt-" + AttemptKey(req.JobID, req.Attempt)
	if req.PrepareCmd != "" { // Takt sends none for --here; a job that has one runs it first
		if out != nil {
			fmt.Fprintf(out, "takt: preparing: %s\n", req.PrepareCmd)
		}
		req.Command = posixPrepared(req.PrepareCmd, req.Command)
	}
	runAs, err := hereRunAs(req.WorkDir)
	if err != nil {
		if out != nil {
			fmt.Fprintln(out, "takt worker:", err)
		}
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	if req.sandboxHelper != "" && runAs != "" {
		return ExecResult{ExitCode: 1, InfraError: "MXC checkout must belong to this worker"}
	}
	req.runAs = runAs
	if req.wrapper, err = jobWrapper(); err != nil {
		if out != nil {
			fmt.Fprintln(out, "takt worker:", err)
		}
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	if req.startWith, err = req.starter(); err != nil {
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	left := leaveNothing(&req)
	jobEnv := req.Env
	if runAs != "" {
		// The person's session (their display, bus, compositor) reaches the
		// job through here-shell's arguments, not systemd-run's or sudo's
		// environment: systemd-run, as the worker, would take their bus for
		// its own, and sudo may reset what it passes on.
		req.session, jobEnv = splitSession(req.Env)
	}
	var cmd *exec.Cmd
	if scoped {
		prepareJobSlices(req.Interactive)
		cmd = exec.CommandContext(ctx, "systemd-run", scopeArgs(req, unit)...)
		cmd.Cancel = func() error { return termThenKill(-cmd.Process.Pid) } // its process group
	} else {
		if note := plainProcessNote(runtime.GOOS, req.MemMB); note != "" && out != nil {
			fmt.Fprintln(out, note)
		}
		argv := append(plainPriorityArgv(req.Interactive), req.processArgs()...)
		cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Cancel = func() error { return termThenKill(-cmd.Process.Pid) } // the whole group
	}

	if req.WorkDir != "" && req.runAs == "" { // a person's folder: their shell enters it (here_unix.go)
		st, err := os.Stat(req.WorkDir)
		if err != nil || !st.IsDir() {
			msg := fmt.Sprintf("working directory does not exist: %s", req.WorkDir)
			if out != nil {
				fmt.Fprintln(out, "takt worker:", msg)
			}
			return ExecResult{ExitCode: 2, InfraError: msg}
		}
		cmd.Dir = req.WorkDir
	}
	env := hostJobEnv()
	workers := jobWorkers(req.Cores, runtime.NumCPU())
	if workers > 0 {
		env = append(env, fmt.Sprintf("TAKT_CORES=%d", workers))
	}
	if req.MemMB > 0 {
		env = append(env, fmt.Sprintf("TAKT_MEM_MB=%d", req.MemMB))
	}
	// Tools start as many workers as it reserved cores (cores.go), unless
	// the job, or the shell that runs it here, says otherwise.
	jobEnv = append(jobEnv, coreEnv(workers, func(k string) bool { return envHas(jobEnv, k) || envHas(env, k) })...)
	cmd.Env = append(env, jobEnv...)
	// The job's Docker containers start in a slice of its own under its
	// cap, and go when it ends (heredocker_linux.go).
	var hd *hereDocker
	if req.sandboxHelper != "" {
		cmd.Env = env
		cmd.Stdin = bytes.NewReader(req.sandboxInput(req.sandboxRoot))
		cmd.Dir = filepath.Dir(req.sandboxHelper)
	} else {
		hd = startHereDocker(req, runAs, out)
	}
	defer hd.close()
	if hd != nil {
		cmd.Env = append(cmd.Env, hd.env())
	}
	if req.runAs != "" {
		// here-shell reads the job's environment from its input, as sudo
		// passes on little of it (shellArgv).
		cmd.Stdin = bytes.NewReader(hereEnvInput(cmd.Env))
	}
	cmd.Stdout = jobOut
	cmd.Stderr = jobOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if missing := req.missingProgram(req.WorkDir, cmd.Env, false); missing != "" {
		return req.withoutProgram(missing, out)
	}
	if len(req.startWith) > 0 {
		if err := req.gate.mark(readyFile); err != nil {
			return ExecResult{ExitCode: 1, InfraError: err.Error()}
		}
		defer func() { req.settleStarter(ctx, &result) }()
	} else if err := req.launch(ctx); err != nil {
		return refusedLaunch(err)
	}
	startTime := time.Now()
	var peakWatchMB int
	var peakWatchCores float64
	var ranContainers bool // a container client ran in its scope
	if err := cmd.Start(); err != nil {
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	cg := ""
	if scoped {
		cg = scopeCgroup(unit)
	}
	cg = jobCgroupDir(unit, cg)
	defer left.watch(ctx, cmd, cg, out)()
	defer left.startLow(cmd.Process.Pid, req.Interactive)()
	capped := false // the kernel holds the job to a cap
	if cg != "" {
		_, capped = cgroupLimitBytes(cg)
	}
	if scoped && req.MemMB > 0 {
		setOOMGroup(cg)
	}
	// A job stuck at its cap with nothing killed is stopped too
	// (capstall.go), and so is one the kernel killed a process of: the
	// whole scope at once, else its process group.
	killJob := func() {
		if cg == "" || writeExisting(filepath.Join(cg, "cgroup.kill"), "1") != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	stall := newCapStall(req, killJob)
	ooms := watchMemCap(func() string { return cg }, limitMB, out, stall, killJob)
	// Its containers' kills at their cap stop it all the same.
	killAll := func() {
		hd.stopContainers()
		killJob()
	}
	var containerOOMs *oomWatch
	// Its containers are capped at its size, which limitMB may exceed.
	atCap := &containerKills{memMB: req.MemMB}
	if hd.cgroupDir() != "" {
		containerOOMs = watchKills(func() string {
			if d := hd.cgroupDir(); isDirPath(d) {
				return d
			}
			return ""
		}, atCap.read, limitMB, out, nil, killAll)
	}
	var overCapMB atomic.Int64 // what the job and its containers used when stopped over its cap
	// Without a scope, nothing else caps it: the worker watches its
	// processes' memory itself (treecap.go).
	var tree *treeCap
	if !scoped {
		tree = watchTreeCap(cmd.Process.Pid, limitMB, out, growthOf(req))
	}
	doneWatch := make(chan struct{})
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		var prevUsec int64
		var prevAt time.Time
		for {
			select {
			case <-doneWatch:
				return
			case now := <-t.C:
				ws := cgroupWorkingSetMB(cg)
				// The job's containers count toward its use and its cap.
				if d := hd.cgroupDir(); d != "" {
					cws := cgroupWorkingSetMB(d)
					ws += cws
					if limitMB > 0 && cws > 0 && ws > limitMB && overCapMB.Load() == 0 {
						overCapMB.Store(int64(ws))
						if out != nil {
							fmt.Fprintf(out, "\ntakt: this job and its containers use %s, more than its %s memory cap: stopping them\n", formatMemCap(ws), formatMemCap(limitMB))
						}
						killAll()
					}
				}
				if ws > peakWatchMB {
					peakWatchMB = ws
				}
				if !ranContainers && cg != "" {
					ranContainers = runsContainerClient(cgroupPIDs(cg))
				}
				if usec := jobCPUUsec(unit, hd); usec > 0 {
					if prevUsec > 0 && usec > prevUsec {
						if dt := now.Sub(prevAt).Seconds(); dt > 0.1 {
							if cores := (float64(usec-prevUsec) / 1e6) / dt; cores > peakWatchCores {
								peakWatchCores = cores
							}
						}
					}
					prevUsec = usec
					prevAt = now
				}
			}
		}
	}()
	err = cmd.Wait()
	close(doneWatch)
	watchWG.Wait()
	kills := ooms.stop(readOOMKills(cg))
	if containerOOMs != nil {
		kills += containerOOMs.stop(atCap.read(hd.cgroupDir()))
	}
	treePeakMB, treeKills := tree.stop()
	kills += treeKills
	peakWatchMB = max(peakWatchMB, treePeakMB)

	wallSec := time.Since(startTime).Seconds()
	if wallSec < 0.05 {
		wallSec = 0.05
	}
	res := ExecResult{PeakMemMB: peakWatchMB, RanContainers: ranContainers || tree.ranContainers(), ContainersCounted: hd.counted()}
	// memory.peak counts page cache a build fills its cap with; the sampled
	// working set is what the job needs. Fall back to it for short jobs.
	if peak := readCgroupPeakMB(unit); peakWatchMB == 0 && peak > res.PeakMemMB {
		res.PeakMemMB = peak
	}
	if usec := jobCPUUsec(unit, hd); usec > 0 {
		avg := (float64(usec) / 1e6) / wallSec
		res.AvgCPUCores = float64(int(avg*10+0.5)) / 10.0
	}
	if peakWatchCores > res.AvgCPUCores {
		res.PeakCPUCores = float64(int(peakWatchCores*10+0.5)) / 10.0
	} else {
		res.PeakCPUCores = res.AvgCPUCores
	}
	if ctx.Err() != context.Canceled { // a stopped job's kills decide nothing
		defer func() {
			settleOOMKills(&result, kills, limitMB, out)
			settleCapStall(&result, stall)
		}()
	}
	if used := int(overCapMB.Load()); used > 0 && ctx.Err() == nil {
		res.ExitCode = 137
		res.InfraError = ""
		res.PeakMemMB = max(res.PeakMemMB, used)
		res.FailReason = capReason(limitMB, "the job and its containers used "+formatMemCap(used))
		return res
	}
	if used := tree.stoppedFor(); used > 0 && ctx.Err() == nil {
		return noRoomResult(res, used)
	}
	if req.MemLimitMB > 0 && res.PeakMemMB == 0 {
		// Over before its first sample: the system's own count, so the next
		// run of a short command isn't sized as an unknown one again.
		res.PeakMemMB = maxRSSMB(cmd.ProcessState)
	}
	if err == nil {
		return res
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.ExitCode = 124
		res.InfraError = "timeout"
		return res
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		res.ExitCode = exitErr.ExitCode()
		ws, hasWS := exitErr.Sys().(syscall.WaitStatus)
		if hasWS && ws.Signaled() && ws.Signal() == syscall.SIGKILL {
			res.ExitCode = 137 // as a shell says it
		}
		sigKill := res.ExitCode == 137 || res.ExitCode == -1
		if kills > 0 {
			return res // settleOOMKills makes it a cap hit
		}
		// Killed near its cap with no kill counted, or before anything was
		// read and with its capped cgroup gone too: the cap all the same.
		// Without either, a missing reading says nothing: anyone may have
		// killed it, or it exits like that by itself, and it ends as any
		// other failed job.
		nearCap := res.PeakMemMB > 0 && res.PeakMemMB >= limitMB*85/100
		uncounted := res.PeakMemMB == 0 && capped && !isDirPath(cg)
		if req.MemMB > 0 && ctx.Err() == nil && sigKill && (nearCap || uncounted) {
			res.ExitCode = 137
			res.FailReason = capReason(limitMB, "")
			return res
		}
		if res.ExitCode == 143 {
			res.InfraError = "signal exit 143"
		}
		return res
	}
	res.ExitCode = 1
	res.InfraError = err.Error()
	return res
}

// setOOMGroup has the kernel kill every process in the cgroup at dir at
// once when it reaches its cap (memory.oom.group). systemd 253 and later
// set it for a scope with OOMPolicy=kill; this covers older ones. The
// scope is in the worker's own user manager, so the file is the worker's.
// Best effort: the first kill stops the job anyway (watchMemCap).
func setOOMGroup(dir string) {
	if dir != "" {
		_ = writeExisting(filepath.Join(dir, "memory.oom.group"), "1")
	}
}

// writeExisting writes s to the file at p, which must exist: a cgroup's
// control files are never created, and a fake cgroup in a test has none.
func writeExisting(p, s string) error {
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(s)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// systemdScopes says whether jobs here run in systemd scopes; tests replace it.
var systemdScopes = hasSystemdUser

// jobCgroupDir is the cgroup an Exec job in unit runs in, given its systemd
// scope's (scoped, "" without one); tests point it at a fake tree.
var jobCgroupDir = func(unit, scoped string) string { return scoped }

// scopeCgroup is the cgroup of the scope unit, in the user manager the
// worker starts its scopes in: its own, or, on a system install, the takt
// account's (the worker runs as that account, with its runtime directory),
// as the manager itself says once the scope is up; cgroupPath's layout
// when it can't tell yet.
func scopeCgroup(unit string) string {
	for i := 0; i < 10; i++ {
		out, err := exec.Command("systemctl", "--user", "show", "-p", "ControlGroup", "--value", unit+".scope").Output()
		if cg := strings.TrimSpace(string(out)); err == nil && strings.HasPrefix(cg, "/") {
			return filepath.Join("/sys/fs/cgroup", cg)
		}
		time.Sleep(50 * time.Millisecond) // systemd-run is still making it
	}
	return cgroupPath(unit)
}

// cgroupPath is where the scope unit's cgroup is in this user's manager,
// which is the takt account's on a system install (the worker's uid).
func cgroupPath(unit string) string {
	uid := os.Getuid()
	return fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/takt.slice/takt-jobs.slice/%s.scope", uid, uid, unit)
}

// cgroupWorkingSetMB is a cgroup's memory minus its inactive file cache,
// the memory it can't give back (what docker stats reports as usage).
func cgroupWorkingSetMB(dir string) int {
	if dir == "" {
		return 0
	}
	cur, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0
	}
	used, _ := strconv.ParseInt(strings.TrimSpace(string(cur)), 10, 64)
	if stat, err := os.ReadFile(filepath.Join(dir, "memory.stat")); err == nil {
		for _, line := range strings.Split(string(stat), "\n") {
			if v, ok := strings.CutPrefix(line, "inactive_file "); ok {
				n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				if n < used {
					used -= n
				}
				break
			}
		}
	}
	return int(used / (1024 * 1024))
}

func readCgroupPeakMB(unit string) int {
	data, err := os.ReadFile(filepath.Join(cgroupPath(unit), "memory.peak"))
	if err != nil {
		return 0
	}
	b, _ := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return int(b / (1024 * 1024))
}

// jobCPUUsec is the CPU time a job in unit has used, its containers' in
// their slice included (heredocker_linux.go).
func jobCPUUsec(unit string, hd *hereDocker) int64 {
	usec := readCgroupCPUUsec(unit)
	if d := hd.cgroupDir(); d != "" {
		usec += cpuUsecAt(d)
	}
	return usec
}

func readCgroupCPUUsec(unit string) int64 { return cpuUsecAt(cgroupPath(unit)) }

// cpuUsecAt is the CPU time the cgroup at dir and everything that ran in
// it have used, 0 when unreadable.
func cpuUsecAt(dir string) int64 {
	data, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			v, _ := strconv.ParseInt(fields[1], 10, 64)
			return v
		}
	}
	return 0
}

// Only a trusted, explicitly enabled worker accepts unsandboxed Linux work.
func linuxNativeEnabled() bool {
	return runtime.GOOS == "linux" && os.Geteuid() != 0 && os.Getenv("TAKT_LINUX_NATIVE") == "1"
}

// A VM request never falls back to running as the logged-in user.
func runNativeMacJob(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if !nativeMacEnabled() && !(req.sandboxHelper != "" && macSandboxEnabled()) {
		return ExecResult{ExitCode: 1, InfraError: "native macOS jobs are disabled on this worker"}
	}
	return runNativeCheckout(ctx, req, out)
}

func runNativeCheckout(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	start := time.Now()
	if why := tidyBeforeJob(out); why != "" {
		return req.withoutRoom(why)
	}
	root, repo, objects, err := checkoutJob("", req, req.RemoteGitURL, true, out)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "git checkout: " + err.Error()}
	}
	req.WorkDir = repo
	req.sandboxRoot = root
	if sub := filepath.Clean(req.WorkSubdir); filepath.IsLocal(sub) {
		req.WorkDir = filepath.Join(repo, sub)
	}
	req.sandboxObjects = objects
	req.Env = append(req.Env, withEnv(req, root, hostJoin)...)
	run := time.Now()
	res := Exec(ctx, req, out)
	res.CheckoutSec, res.RunSec = run.Sub(start).Seconds(), time.Since(run).Seconds()
	return res
}
