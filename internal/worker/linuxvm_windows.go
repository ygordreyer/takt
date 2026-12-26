//go:build windows

package worker

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows/registry"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// A Windows machine runs Linux container jobs in Takt's own WSL 2 distro
// (wsl.go says how). This is the Windows side: what WSL the machine has,
// the distro's import and start, each job's hand-over, and its stop when
// idle. Nothing here needs an administrator; what does (installing WSL,
// the Virtual Machine Platform) is the fix the machine's Linux VM setting
// shows until someone runs it once.

// linuxVMsCapable says whether this machine could run the Linux VM: any
// Windows machine but a Windows job's own VM.
func linuxVMsCapable() bool { return os.Getenv(ephemeralEnv) == "" }

func wslExe() string {
	win := os.Getenv("SystemRoot")
	if win == "" {
		win = `C:\Windows`
	}
	return filepath.Join(win, "System32", "wsl.exe")
}

// wslCmd is wsl.exe with args, with no console window, printing UTF-8
// where it can.
func wslCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, wslExe(), args...)
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	hideConsole(cmd)
	return cmd
}

// wslRun runs wsl.exe with args for at most timeout and returns what it
// printed, decoded, and its exit code (-1 when it didn't run).
func wslRun(ctx context.Context, timeout time.Duration, args ...string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := wslCmd(ctx, args...).CombinedOutput()
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		code = -1
	}
	return decodeWSLOutput(out), code
}

// wslCacheTTL is how long a reading of WSL is reused, as for the Hypervisor
// Platform: what it finds changes only when someone installs something.
const wslCacheTTL = 5 * time.Minute

var (
	wslMu   sync.Mutex
	wslAt   time.Time
	wslLast wslHost
)

func detectWSLHost() wslHost { return detectWSLHostFresh(false) }

// detectWSLHostFresh reads what this machine has for WSL 2, at most every
// few minutes, kept in the worker's memory; fresh reads it again now.
func detectWSLHostFresh(fresh bool) wslHost {
	wslMu.Lock()
	defer wslMu.Unlock()
	if !fresh && !wslAt.IsZero() && time.Since(wslAt) < wslCacheTTL {
		return wslLast
	}
	wslLast, wslAt = readWSLHost(), time.Now()
	return wslLast
}

func readWSLHost() wslHost {
	var h wslHost
	h.Exe = fileExists(wslExe())
	if !h.Exe {
		return h
	}
	h.Hypervisor, h.FirmwareVirt, h.VMP, h.Known = wslVirt()
	h.RestartPending = WindowsRestartPending()
	if !wslServicePresent() {
		// Only the stub that offers to install WSL is here: asked
		// anything, it waits a minute for a key press. Never ask it.
		return h
	}
	ctx := context.Background()
	status, code := wslRun(ctx, 15*time.Second, "--status")
	h.Installed = code == 0 && !wslNotInstalled(status)
	h.NeedsUpdate = !h.Installed && wslNeedsUpdate(status)
	h.WSL2Problem = parseWSLStatus(status)
	if v, code := wslRun(ctx, 15*time.Second, "--version"); code == 0 {
		h.Version = parseWSLVersion(v)
	}
	if h.Installed {
		h.Distro = wslDistroExists(ctx)
	}
	return h
}

func wslVirt() (hypervisor, firmware bool, vmp int, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", wslVirtCommand)
	hideConsole(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false, false, 0, false
	}
	return parseWSLVirt(string(out))
}

// wslServices are the services an installed WSL has: WSLService for WSL
// from the Store or `wsl --install` (Windows 11, recent Windows 10),
// LxssManager for the inbox WSL the optional feature turns on. A Windows
// with neither has only wsl.exe's stub.
var wslServices = []string{"WSLService", "LxssManager"}

// wslServicePresent says whether WSL is installed, from the registry
// and WSL's own folder: any user may read them, and it starts nothing.
func wslServicePresent() bool {
	if pf := os.Getenv("ProgramFiles"); pf != "" && fileExists(filepath.Join(pf, "WSL", "wsl.exe")) {
		return true
	}
	for _, s := range wslServices {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+s, registry.QUERY_VALUE)
		if err == nil {
			k.Close()
			return true
		}
	}
	return false
}

func wslDistroExists(ctx context.Context) bool {
	out, _ := wslRun(ctx, 30*time.Second, "--list", "--quiet")
	return slices.Contains(parseWSLList(out), LinuxVMName)
}

func wslDistroRunning(ctx context.Context) bool {
	out, _ := wslRun(ctx, 30*time.Second, "--list", "--running", "--quiet")
	return slices.Contains(parseWSLList(out), LinuxVMName)
}

// probeLinuxVMHost is what the coordinator learns about running the Linux
// VM here: what is missing, and the fix, which the machine's Linux VM
// setting shows while it can't be turned on.
func probeLinuxVMHost(fresh bool) *model.HostCheck {
	if !linuxVMsCapable() {
		return nil
	}
	missing, fix := detectWSLHostFresh(fresh).problem()
	if missing == "" {
		startLinuxVMSetup(fresh)
	}
	return &model.HostCheck{Missing: missing, Fix: fix}
}

// linuxVMAvailable says whether this machine can run container jobs in its
// WSL distro now: WSL 2 works here, and its distro has been set up, the
// last time too (wslsetup.go).
func linuxVMAvailable() bool {
	if !linuxVMsCapable() {
		return false
	}
	if missing, _ := detectWSLHost().problem(); missing != "" {
		return false
	}
	return planLinuxVMSetup(loadLinuxVMSetup(), linuxVMSettingUp.Load(), false, time.Now()).Ready
}

// linuxVMSettingUp says a setup of the distro runs in the background.
var linuxVMSettingUp atomic.Bool

// startLinuxVMSetup sets the distro up in the background, with the Linux
// VM on and WSL 2 working, when it never has been, or its last setup failed
// and it is time to try again (fresh: someone asked the machine to check
// again).
func startLinuxVMSetup(fresh bool) {
	if !linuxVMOn() || !planLinuxVMSetup(loadLinuxVMSetup(), linuxVMSettingUp.Load(), fresh, time.Now()).Start {
		return
	}
	if !linuxVMSettingUp.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer linuxVMSettingUp.Store(false)
		// It counts as a job, so the idle check leaves the distro up meanwhile.
		jobs := filepath.Join(linuxVMStateDir(), "jobs")
		_ = os.MkdirAll(jobs, 0o755)
		mark := filepath.Join(jobs, "setup")
		_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
		defer func() {
			_ = os.Remove(mark)
			touchLinuxVMActive()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		fmt.Fprintf(os.Stderr, "takt worker: setting up the Linux VM (WSL 2 distro %s)\n", LinuxVMName)
		err := ensureWSLDistro(ctx, os.Stderr, false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "takt worker: the Linux VM couldn't set itself up: %v\n", err)
		}
		recordLinuxVMSetup(err, time.Now())
		expireStaticProbe()
	}()
}

// linuxVMSize is the WSL 2 VM's size here, and where it came from.
func linuxVMSize() (memMB, cores int, note string) {
	total, _, _ := probeMemory()
	home, _ := os.UserHomeDir()
	cfg, _ := os.ReadFile(filepath.Join(home, ".wslconfig"))
	return wslSize(string(cfg), total, runtime.NumCPU())
}

// linuxVMDocker is the Docker engine this machine offers through its
// distro: what WSL gives its VM.
func linuxVMDocker() *model.DockerEngine {
	mem, cores, _ := linuxVMSize()
	return wslDocker(runtime.GOARCH, mem, cores)
}

// linuxVMReadiness is what the Linux VM still needs here, when it is on.
// With it off (a Windows machine's default), a machine without WSL says
// so, as a note: nothing waits, but the Linux VM can't be turned on.
func linuxVMReadiness() []model.ReadyItem {
	if !linuxVMsCapable() {
		return nil
	}
	if !linuxVMOn() {
		if h := detectWSLHost(); h.Exe && !h.Installed {
			return []model.ReadyItem{wslMissingNote(h)}
		}
		return nil
	}
	missing, fix := detectWSLHost().problem()
	if missing != "" {
		return []model.ReadyItem{{What: "Linux VM", Detail: missing + "; container jobs run in WSL 2 here", Fix: fix}}
	}
	if p := planLinuxVMSetup(loadLinuxVMSetup(), linuxVMSettingUp.Load(), false, time.Now()); p.Note != nil {
		return []model.ReadyItem{*p.Note}
	}
	return nil
}

// runContainerInWSL runs a container job in the distro, starting it (and
// making it, the first time) when it isn't running.
func runContainerInWSL(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if !linuxVMOn() {
		return ExecResult{ExitCode: 1, InfraError: "the Linux VM for containers is off on this machine"}
	}
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	_ = os.MkdirAll(jobs, 0o755)
	mark := filepath.Join(jobs, sanitizeUnit(req.JobID))
	// The marker names this process: a job stopped from outside never
	// removes it, and the idle check drops it once the process is gone.
	_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer func() {
		_ = os.Remove(mark)
		touchLinuxVMActive()
	}()
	touchLinuxVMActive()
	if err := ensureWSLDistro(ctx, out, req.CanaryVersion != ""); err != nil {
		if ctx.Err() != nil {
			return ExecResult{ExitCode: 124, InfraError: "timeout"}
		}
		if req.CanaryVersion == "" {
			// The machine offers no container jobs until a setup works
			// again, and its readiness says why (wslsetup.go).
			recordLinuxVMSetup(err, time.Now())
			expireStaticProbe()
		}
		return ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): " + err.Error()}
	}
	if req.CanaryVersion == "" {
		if st := loadLinuxVMSetup(); !st.Done || st.Error != "" {
			recordLinuxVMSetup(nil, time.Now())
			expireStaticProbe()
		}
	}
	// WSL's clock stops while Windows sleeps: never start a job behind. On
	// a system install the distro is the service account's, and so is this
	// worker's wsl.exe, which reaches it as root the same way.
	noteHostSkew(req.SentAt, time.Now(), out)
	if err := syncGuestClock(ctx, wslRoot, time.Now, out); err != nil {
		return ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): " + err.Error()}
	}
	if winBuildRunning(windowsImageDir()) {
		// Seen: a build unpacking small packages for 2 minutes while the
		// machine pulled its 25 GB Windows image onto the same disk.
		fmt.Fprintln(out, "takt: this machine is getting its Windows image meanwhile (tens of GB on the same disk), so the Linux VM's disk is slower until that is done")
	}
	cache := paths.CacheDir()
	mirror := req.RemoteGitURL
	if mirror == "" {
		mirror = filepath.Join(cache, "mirrors", req.RepoID+".git")
	}
	vr := vmJobRequest{}
	var ok bool
	if vr.Mirror, ok = wslPath(mirror); !ok {
		return ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): WSL can't see " + mirror + " (Takt's cache must be on a local drive; TAKT_CACHE_DIR moves it)"}
	}
	if len(req.Artifacts) > 0 {
		// Where the coordinator collects artifacts from, as on any worker.
		dir := filepath.Join(cache, "worktrees", req.RepoID, req.JobID)
		_ = os.RemoveAll(dir)
		if os.MkdirAll(dir, 0o755) == nil {
			vr.ArtifactsTo, _ = wslPath(dir)
		}
	}
	bin := "/usr/local/bin/takt"
	if req.CanaryVersion != "" {
		bin += "-canary" // never replaces the distro's live takt
	}
	req.SealedSecrets = "" // already opened into req.Env; it travels on stdin only
	// The distro has no link config of its own: it reaches the registry with
	// this machine's, which travels on stdin only like the secrets.
	req.Registry = registryFor(req)
	vr.Request = req
	payload, _ := json.Marshal(vr)
	if err := req.launch(ctx); err != nil {
		return refusedLaunch(err)
	}
	cmd := wslCmd(ctx, wslExecArgs(wslUser, bin, "worker", "vm-container")...)
	cmd.Stdin = bytes.NewReader(payload)
	// The job's log comes back on stderr, its result alone on stdout.
	var result bytes.Buffer
	stderr := &tailBuffer{max: 4096}
	cmd.Stdout = &result
	cmd.Stderr = io.MultiWriter(joblog.Own(out), stderr)
	err := cmd.Run()
	var res ExecResult
	if json.Unmarshal(result.Bytes(), &res) == nil {
		return res
	}
	if ctx.Err() != nil {
		return ExecResult{ExitCode: 124, InfraError: "timeout"}
	}
	msg := "no result from the Linux VM"
	if err != nil {
		msg = err.Error()
	}
	return ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): " + msg + ": " + strings.TrimSpace(lastLines(joblog.Plain(decodeWSLOutput([]byte(stderr.String()))), 3))}
}

// ensureWSLDistro makes Takt's distro the first time, sets it up, starts
// Docker's daemon in it when it isn't running, and installs this takt
// build in it. It is quick when all is in place.
func ensureWSLDistro(ctx context.Context, out io.Writer, canary bool) error {
	dir := linuxVMStateDir()
	_ = os.MkdirAll(dir, 0o755)
	if unlock, err := filelock.Lock(filepath.Join(dir, "boot.lock")); err == nil {
		defer unlock()
	}
	if missing, fix := detectWSLHost().problem(); missing != "" {
		return fmt.Errorf("%s; do this once on this machine: %s", missing, fix)
	}
	if !wslDistroExists(ctx) {
		if err := importWSLDistro(ctx, out); err != nil {
			return err
		}
	}
	if !wslDockerAnswers(ctx) {
		mem, cores, note := linuxVMSize()
		fmt.Fprintf(out, "takt: starting the Linux VM (WSL 2 distro %s; WSL gives it %d cores and %s, %s; .wslconfig in your user folder sets them)\n",
			LinuxVMName, cores, formatMemCap(mem), note)
		if o, code := wslScript(ctx, "root", wslProvisionScript(coordinatorHostsLine(ctx))); code != 0 {
			return fmt.Errorf("setting the distro up: %s", lastLines(o, 3))
		}
		keeper := exec.Command(wslExe(), wslExecArgs("root", "/bin/sh", wslDockerd)...)
		keeper.Env = append(os.Environ(), "WSL_UTF8=1")
		if err := startDetached(keeper); err != nil {
			return fmt.Errorf("starting Docker in the distro: %v", err)
		}
		deadline := time.Now().Add(2 * time.Minute)
		for !wslDockerAnswers(ctx) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if time.Now().After(deadline) {
				o, _ := wslScript(ctx, "root", "tail -n 5 /var/log/dockerd.log")
				return fmt.Errorf("Docker didn't start in the distro within 2 minutes: %s", lastLines(o, 3))
			}
			time.Sleep(2 * time.Second)
		}
	}
	// The distro gets takt from Windows, through /mnt/c, never from the
	// coordinator's address: inside WSL 2's NAT, 127.0.0.1 is the distro
	// itself, and Windows Firewall may keep it from Windows' other
	// addresses (vmbuild.go). That holds in WSL's mirrored mode too.
	get, err := linkGetter()
	if err != nil {
		return err
	}
	staged, err := stageVMBuild(ctx, get, dir, runtime.GOARCH, model.BuildVersion, canary)
	if err != nil {
		return err
	}
	src, ok := wslPath(staged)
	if !ok {
		return fmt.Errorf("WSL can't see %s (Takt's cache must be on a local drive; TAKT_CACHE_DIR moves it)", staged)
	}
	if o, code := wslScript(ctx, "root", wslTaktInstallScript(src, model.BuildVersion, canary)); code != 0 {
		return fmt.Errorf("installing takt %s in the distro: %s", model.BuildVersion, lastLines(o, 3))
	}
	return nil
}

// wslScript runs a shell script in the distro as user, from stdin (a
// command line through wsl.exe would need Windows' quoting and the
// shell's), and returns what it printed and its exit code.
func wslScript(ctx context.Context, user, script string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute) // the first one installs Docker
	defer cancel()
	cmd := wslCmd(ctx, wslExecArgs(user, "/bin/sh", "-s")...)
	cmd.Stdin = strings.NewReader(script)
	o, err := cmd.CombinedOutput()
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		code = -1
		o = append(o, []byte(err.Error())...)
	}
	return decodeWSLOutput(o), code
}

// wslRoot runs a script as root in the distro, for the clock (guestRun).
func wslRoot(ctx context.Context, script string) (string, error) {
	o, code := wslScript(ctx, "root", script)
	if code != 0 {
		return o, fmt.Errorf("exit %d: %s", code, strings.TrimSpace(lastLines(o, 2)))
	}
	return o, nil
}

func wslDockerAnswers(ctx context.Context) bool {
	if !wslDistroRunning(ctx) {
		return false
	}
	_, code := wslRun(ctx, 20*time.Second, wslExecArgs(wslUser, "docker", "info", "--format", "{{.ServerVersion}}")...)
	return code == 0
}

// coordinatorHostsLine is the coordinator's address for the distro's
// /etc/hosts: its name may resolve only on Windows (a .local name).
func coordinatorHostsLine(ctx context.Context) string {
	cfg, err := loadLinkConfig()
	if err != nil {
		return ""
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || net.ParseIP(u.Hostname()) != nil {
		return ""
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", u.Hostname())
	if err != nil || len(ips) == 0 {
		return ""
	}
	return ips[0].String() + " " + u.Hostname() + " # takt"
}

// importWSLDistro downloads Alpine's root filesystem, checks it, and
// imports it as Takt's distro, in WSL 2, in Takt's cache folder.
func importWSLDistro(ctx context.Context, out io.Writer) error {
	spec, ok := wslRootfs[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("no Linux root filesystem for %s", runtime.GOARCH)
	}
	dir := linuxVMStateDir()
	fmt.Fprintf(out, "takt: creating the Linux VM, WSL 2 distro %s, from %s (once)\n", LinuxVMName, spec.URL)
	tarPath := filepath.Join(dir, "rootfs.tar")
	defer os.Remove(tarPath)
	if err := downloadRootfs(ctx, spec.URL, spec.SHA256, tarPath); err != nil {
		return err
	}
	o, code := wslRun(ctx, 10*time.Minute, wslImportArgs(filepath.Join(dir, "wsl"), tarPath)...)
	if code != 0 {
		return fmt.Errorf("wsl --import: %s", lastLines(o, 3))
	}
	return nil
}

// downloadRootfs fetches a .tar.gz, checks its SHA-256, and writes it
// unpacked to a .tar at dst.
func downloadRootfs(ctx context.Context, src, sum, dst string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("downloading the root filesystem: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading the root filesystem: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return fmt.Errorf("downloading the root filesystem: %w", err)
	}
	if got := sha256.Sum256(raw); hex.EncodeToString(got[:]) != sum {
		return fmt.Errorf("the root filesystem from %s isn't the one Takt knows (SHA-256 %x)", src, got)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, gz); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// stopIdleLinuxVM stops the distro once no job has used it for
// LinuxVMIdle: `wsl --terminate`, which touches no other distro.
func stopIdleLinuxVM() {
	dir := linuxVMStateDir()
	entries, _ := os.ReadDir(filepath.Join(dir, "jobs"))
	for _, e := range entries {
		path := filepath.Join(dir, "jobs", e.Name())
		raw, _ := os.ReadFile(path)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && takt(pid) {
			return // a job is running in it
		}
		_ = os.Remove(path)
	}
	active := filepath.Join(dir, "last-active")
	info, err := os.Stat(active)
	if err != nil || time.Since(info.ModTime()) < LinuxVMIdle {
		return
	}
	// Idle: stop it if it runs, and forget the time, so this asks WSL once,
	// not each minute until the next job.
	defer os.Remove(active)
	ctx := context.Background()
	if !fileExists(wslExe()) || !wslDistroRunning(ctx) {
		return
	}
	fmt.Fprintf(os.Stderr, "takt worker: stopping the Linux VM (WSL distro %s) after %s without jobs\n", LinuxVMName, LinuxVMIdle)
	_, _ = wslRun(ctx, time.Minute, wslTerminateArgs()...)
}

// stopWSLJob removes a stopped job's containers in the distro, when it ran
// there: ending its runner on Windows ends wsl.exe, not what it started.
func stopWSLJob(jobID string) {
	if _, err := os.Stat(filepath.Join(linuxVMStateDir(), "jobs", sanitizeUnit(jobID))); err != nil {
		return
	}
	_, _ = wslRun(context.Background(), time.Minute, wslExecArgs(wslUser, "/usr/local/bin/takt", "worker", "stop", jobID)...)
}

// wslTidy has the takt in Takt's WSL distro tidy the distro's disk by the
// rules for a VM Takt owns, when the distro runs; it never starts it.
// Tests replace it.
var wslTidy = func(ctx context.Context) (string, error) {
	if !fileExists(wslExe()) || !wslDistroRunning(ctx) {
		return "", errVMNotRunning
	}
	// A pass counts as a job, so the idle check leaves the distro up meanwhile.
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	_ = os.MkdirAll(jobs, 0o755)
	mark := filepath.Join(jobs, "disk-tidy")
	_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer func() {
		_ = os.Remove(mark)
		touchLinuxVMActive()
	}()
	cmd := wslCmd(ctx, wslExecArgs(wslUser, "/usr/local/bin/takt", "worker", "tidy-disk", "--vm")...)
	cmd.Stderr = os.Stderr // what it removed, and what it couldn't
	out, err := cmd.Output()
	return decodeWSLOutput(out), err
}

// updateVMTakt brings the takt in the distro to this build when the distro
// runs; it never starts it.
var updateVMTakt = func(ctx context.Context, log io.Writer) error {
	if !fileExists(wslExe()) || !wslDistroRunning(ctx) {
		return nil
	}
	return ensureWSLDistro(ctx, log, false)
}

// readVMDiskNow reads the distro's Docker disk, when it runs.
func readVMDiskNow(ctx context.Context) (free, size uint64, err error) {
	if !fileExists(wslExe()) || !wslDistroRunning(ctx) {
		return 0, 0, errVMNotRunning
	}
	out, code := wslRun(ctx, time.Minute, wslExecArgs(wslUser, "/bin/sh", "-c", vmDFCommand)...)
	free, size, ok := parseDF(out)
	if code != 0 || !ok {
		return 0, 0, fmt.Errorf("df in the distro: %s", lastLines(out, 1))
	}
	return free, size, nil
}

// vmDiskGrowPlan says how to give the distro a bigger disk: WSL grows its
// virtual disk by itself up to its maximum, which --resize raises (WSL 2.5
// or later); a full Windows drive needs room on the drive instead.
func vmDiskGrowPlan(d model.VMDisk) vmGrowPlan {
	return vmGrowPlan{
		Fix: fmt.Sprintf("wsl --manage %s --resize %dGB", LinuxVMName, grownDiskGB(int((d.SizeBytes+(1<<30)-1)>>30))),
		Why: "; to give it more room",
	}
}

// loadVMDiskGrowing: Takt never stops the distro to grow its disk.
func loadVMDiskGrowing() (vmDiskGrowth, bool) { return vmDiskGrowth{}, false }

// grownDiskGB is the size a VM disk of cur GB grows to: half again, in
// steps of 10 GB.
func grownDiskGB(cur int) int {
	return (cur*3/2 + 9) / 10 * 10
}
