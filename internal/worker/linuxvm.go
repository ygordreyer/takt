//go:build !windows

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/launchd"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// A Mac runs Linux container jobs in one Linux VM that starts when a job
// needs it and stops after LinuxVMIdle without one. Its disk stays, so
// Docker images and build caches survive between runs; memory is only
// taken while Linux work runs. The Mac's takt cache, where its worker
// checks out each job, is shared into the VM at the same path, so the
// container mounts the checkout exactly as on a Linux worker.

// LinuxVMImage is the Tart image the Linux VM starts from.
var LinuxVMImage = "ghcr.io/cirruslabs/ubuntu:latest"

// LinuxVMDiskGB is the VM's disk; it grows when it fills (growLinuxVMDisk).
var LinuxVMDiskGB = 120

// The VM is what the Mac offers Linux jobs: all of it but what macOS keeps
// (SharedVMSize). macOS commits a VM's memory only as the guest uses it, an
// idle virtual CPU costs nothing, and the VM stops when Linux work does, so
// a VM this size takes from the Mac what its jobs use, not what it could.
var LinuxVMCPUs, LinuxVMMemMB = macLinuxVMSize()

func macLinuxVMSize() (cpus, memMB int) {
	total, ok := sysctlMemSize()
	if !ok {
		return 6, 8192 // not a Mac, or unreadable: the size it used to have
	}
	return SharedVMSize(int(total>>20), runtime.NumCPU())
}

// SharedVMSize is the size of a VM that runs many jobs on a machine of
// totalMB and cpus: everything but what the host keeps for itself, at
// least 4 GB or a quarter of its memory, and 2 cores.
func SharedVMSize(totalMB, cpus int) (vmCPUs, vmMemMB int) {
	keep := max(4096, totalMB/4)
	return max(cpus-2, 1), max(totalMB-keep, 2048)
}

const (
	linuxVMAgent = "now.takt.linuxvm"
	vmShareTag   = "takt"
	vmShareMount = "/mnt/takt-share"
	vmTaktBin    = "/usr/local/bin/takt"
)

// linuxVMAvailable says whether this Mac can run Linux jobs in its VM:
// Tart is here and the VM, or the image it starts from, is downloaded.
func linuxVMAvailable() bool {
	if runtime.GOOS != "darwin" || vmsUnsupported() != "" {
		return false
	}
	all := tartList("")
	return all[LinuxVMName] || tartHas(all, LinuxVMImage)
}

// linuxVMDocker is the Docker engine the Mac offers through its VM.
func linuxVMDocker() *model.DockerEngine {
	return &model.DockerEngine{Platform: "linux/" + runtime.GOARCH, CPUs: LinuxVMCPUs, MemMB: LinuxVMMemMB, Compose: true}
}

// runContainerInLinuxVM runs a container job in the Mac's Linux VM,
// starting it first if it isn't running.
func runContainerInLinuxVM(ctx context.Context, req ExecRequest, repoRoot string, out io.Writer) ExecResult {
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	_ = os.MkdirAll(jobs, 0o755)
	mark := filepath.Join(jobs, sanitizeUnit(req.JobID))
	// The marker names this process: a job stopped from outside (cancelled,
	// killed) never removes it, and the idle check drops it once it's gone.
	_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer func() {
		_ = os.Remove(mark)
		touchLinuxVMActive()
	}()
	touchLinuxVMActive()
	if err := ensureLinuxVMRunning(ctx, out, req.CanaryVersion != ""); err != nil {
		return ExecResult{ExitCode: 1, InfraError: "Linux VM: " + err.Error()}
	}
	// A Tart guest's clock stops while the Mac sleeps: never start a job
	// behind. On a system install the VM is the takt account's detached
	// `tart run`, and this worker runs as that account, so tart exec reaches it the same way.
	noteHostSkew(req.SentAt, time.Now(), out)
	if err := syncGuestClock(ctx, tartRoot, time.Now, out); err != nil {
		return ExecResult{ExitCode: 1, InfraError: "Linux VM: " + err.Error()}
	}
	vmBin := vmTaktBin
	if req.CanaryVersion != "" {
		vmBin = vmTaktBin + "-canary" // never replaces the VM's live takt
	}
	req.SealedSecrets = "" // already opened into req.Env; it travels on stdin only
	// The VM has no link config of its own: it reaches the registry with the
	// Mac's, which travels on stdin only like the secrets.
	req.Registry = registryFor(req)
	payload, _ := json.Marshal(vmJobRequest{Request: req, RepoRoot: repoRoot, ObjectsDir: req.objectsDir, WithObjects: req.withObjects})
	if err := req.launch(ctx); err != nil {
		return refusedLaunch(err)
	}
	// The job's log comes back on stderr, its result alone on stdout.
	cmd := exec.CommandContext(ctx, tartBin(), "exec", "-i", LinuxVMName, vmBin, "worker", "vm-container")
	cmd.Stdin = strings.NewReader(string(payload))
	var result bytes.Buffer
	tail := &tailBuffer{max: 4096}
	cmd.Stdout = &result
	cmd.Stderr = io.MultiWriter(joblog.Own(out), tail)
	err := cmd.Run()
	var res ExecResult
	if json.Unmarshal(result.Bytes(), &res) == nil {
		return res
	}
	if ctx.Err() != nil {
		return ExecResult{ExitCode: 124, InfraError: "timeout"}
	}
	msg := "no result from the VM"
	if err != nil {
		msg = err.Error()
	}
	return ExecResult{ExitCode: 1, InfraError: "Linux VM: " + msg + ": " + strings.TrimSpace(lastLines(joblog.Plain(tail.String()), 3))}
}

// ensureLinuxVMRunning creates the VM once, boots it if it's down, and makes
// sure the shared cache, Docker, and a takt matching this one are in it.
func ensureLinuxVMRunning(ctx context.Context, out io.Writer, canary bool) error {
	_ = os.MkdirAll(linuxVMStateDir(), 0o755)
	unlock := lockFile(filepath.Join(linuxVMStateDir(), "boot.lock"))
	defer unlock()
	if !tartList("local")[LinuxVMName] {
		fmt.Fprintf(out, "takt: creating the Linux VM from %s (once)\n", LinuxVMImage)
		if _, err := tart(ctx, "clone", LinuxVMImage, LinuxVMName); err != nil {
			return err
		}
		if _, err := tart(ctx, "set", LinuxVMName, "--disk-size", fmt.Sprint(LinuxVMDiskGB)); err != nil {
			return err
		}
	}
	if !linuxVMAnswers(ctx) {
		// Sized at every boot, so a VM made smaller by an older Takt, or
		// on a Mac since upgraded, gets the Mac's size as it is now.
		if _, err := tart(ctx, "set", LinuxVMName, "--cpu", fmt.Sprint(LinuxVMCPUs), "--memory", fmt.Sprint(LinuxVMMemMB)); err != nil {
			return err
		}
		growLinuxVMDisk(ctx, out)
		if err := bootLinuxVM(ctx, out); err != nil {
			return err
		}
	}
	return provisionLinuxVM(ctx, out, canary)
}

// bootLinuxVM starts the stopped VM and waits until it answers.
func bootLinuxVM(ctx context.Context, out io.Writer) error {
	fmt.Fprintln(out, "takt: starting the Linux VM")
	if err := startLinuxVMAgent(); err != nil {
		return err
	}
	deadline := time.Now().Add(4 * time.Minute)
	for !linuxVMAnswers(ctx) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return errors.New(linuxVMTimeoutText(linuxVMLogPath()))
		}
		time.Sleep(2 * time.Second)
	}
	return nil
}

// linuxVMLogPath is where the Linux VM's `tart run` writes its log.
func linuxVMLogPath() string {
	if _, sys := paths.SystemInstall(); sys {
		return filepath.Join(linuxVMStateDir(), "vm.log")
	}
	return "~/Library/Logs/takt-linux-vm.log"
}

// linuxVMTimeoutText is what a job lost to a Linux VM that never answered
// says: where to look next, not only that it timed out.
func linuxVMTimeoutText(log string) string {
	return "the VM didn't answer within 4 minutes. Its log says why: " + log +
		". takt doctor checks this Mac; a Mac that is itself a VM often can't start VMs (no nested virtualization)"
}

// growLinuxVMDisk gives the stopped VM a bigger disk when its last reading
// was short even after tidying, and the Mac keeps keepFreePercent free
// with it (Tart only grows a disk, and only while the VM is stopped). The
// provisioning grows the VM's filesystem into it as the VM boots.
func growLinuxVMDisk(ctx context.Context, out io.Writer) {
	cur, to, ok := vmDiskGrowTarget(ctx, out)
	if !ok {
		return
	}
	if err := vmOps.setDisk(ctx, to); err != nil {
		fmt.Fprintf(out, "takt: growing the Linux VM's disk to %d GB: %v\n", to, err)
		return
	}
	vmDiskGrown(ctx, out, cur, to)
}

// vmDiskGrowTarget is the size to grow the VM's disk to, from cur GB: ok
// when its last reading is short, was taken since the disk last grew (one
// from before still counts the old size), and the Mac has the room.
func vmDiskGrowTarget(ctx context.Context, out io.Writer) (cur, to int, ok bool) {
	d, have := loadVMDisk()
	if !have || !vmDiskShort(d) || !d.At.After(lastVMDiskGrowth()) {
		return 0, 0, false
	}
	cur = vmOps.diskGB(ctx)
	macFree, macSize, okMac := vmOps.hostDisk()
	if cur <= 0 || !okMac {
		return 0, 0, false
	}
	if to = planVMDiskGrowth(cur, macFree, macSize); to <= cur {
		fmt.Fprintf(out, "takt: the Linux VM's disk is short (%d%% free), and this Mac hasn't the room to grow it\n", d.FreePercent())
		return 0, 0, false
	}
	return cur, to, true
}

// vmDiskGrown records that the VM's disk grew, and says so in the log and
// the coordinator's event log.
func vmDiskGrown(ctx context.Context, out io.Writer, from, to int) {
	p := filepath.Join(linuxVMStateDir(), "disk-grown")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(time.Now().Format(time.RFC3339Nano)), 0o644)
	tartDiskCache.Lock()
	tartDiskCache.at = time.Time{} // the probe asks Tart again
	tartDiskCache.Unlock()
	fmt.Fprintf(out, "takt: grew the Linux VM's disk from %d GB to %d GB\n", from, to)
	if ReportEvent != nil {
		_ = ReportEvent(ctx, "disk", fmt.Sprintf("grew the Linux VM's disk on %s from %d GB to %d GB", tidyMachineName(), from, to))
	}
}

// lastVMDiskGrowth is when Takt last grew the VM's disk, or the zero time.
func lastVMDiskGrowth() time.Time {
	b, err := os.ReadFile(filepath.Join(linuxVMStateDir(), "disk-grown"))
	if err != nil {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
	return t
}

// linuxVMOps is what growing the running VM's disk does to the VM and
// asks of the Mac; tests replace it.
type linuxVMOps struct {
	running  func(ctx context.Context) bool
	diskGB   func(ctx context.Context) int
	hostDisk func() (free, size uint64, ok bool)
	stop     func(ctx context.Context) error
	setDisk  func(ctx context.Context, gb int) error
	boot     func(ctx context.Context, out io.Writer) error
	read     func(ctx context.Context) (free, size uint64, err error)
}

var vmOps = linuxVMOps{
	running: linuxVMRunning,
	diskGB:  tartDiskGB,
	hostDisk: func() (uint64, uint64, bool) {
		free, size, _, ok := statDisk(tartHome())
		return free, size, ok
	},
	stop: stopLinuxVMForGrowth,
	setDisk: func(ctx context.Context, gb int) error {
		_, err := tart(ctx, "set", LinuxVMName, "--disk-size", fmt.Sprint(gb))
		return err
	},
	boot: func(ctx context.Context, out io.Writer) error {
		if err := bootLinuxVM(ctx, out); err != nil {
			return err
		}
		return provisionLinuxVM(ctx, out, false) // grows the filesystem into the new space
	},
	read: readVMDiskNow,
}

// growRunningLinuxVMDisk grows the running VM's disk when its reading is
// still short after a pass and the Mac has the room, rather than waiting
// for the VM to stop on its own, which it rarely does on a busy Mac. Only
// with no job in the VM: it stops the VM, grows its disk and starts it
// again, and the provisioning grows its filesystem as it boots. Meanwhile
// the probe says the VM is growing its disk, so the coordinator places no
// container job here, and one sent anyway waits for the boot lock.
func growRunningLinuxVMDisk(ctx context.Context, out io.Writer) {
	unlock := lockFile(filepath.Join(linuxVMStateDir(), "boot.lock"))
	defer unlock()
	if !vmOps.running(ctx) {
		return // stopped: it grows as it next starts (growLinuxVMDisk)
	}
	cur, to, ok := vmDiskGrowTarget(ctx, out)
	if !ok {
		return
	}
	// Under the boot lock: a job marks itself before it takes the lock, so
	// one that comes now waits for the VM to be back.
	if linuxVMJobRunning() {
		fmt.Fprintf(out, "takt: the Linux VM's disk is short; Takt grows it to %d GB once no job runs in it\n", to)
		return
	}
	state := filepath.Join(linuxVMStateDir(), "growing.json")
	b, _ := json.Marshal(vmDiskGrowth{From: cur, To: to, PID: os.Getpid(), At: time.Now()})
	if err := os.WriteFile(state, b, 0o644); err != nil {
		return
	}
	defer os.Remove(state)
	// The idle check leaves the VM alone while it grows.
	mark := filepath.Join(linuxVMStateDir(), "jobs", "disk-grow")
	_ = os.MkdirAll(filepath.Dir(mark), 0o755)
	_ = os.WriteFile(mark, []byte(fmt.Sprint(os.Getpid())), 0o644)
	defer os.Remove(mark)
	fmt.Fprintf(out, "takt: stopping the Linux VM to grow its disk from %d GB to %d GB\n", cur, to)
	if err := vmOps.stop(ctx); err != nil {
		fmt.Fprintf(out, "takt: stopping the Linux VM: %v\n", err)
	} else if err := vmOps.setDisk(ctx, to); err != nil {
		fmt.Fprintf(out, "takt: growing the Linux VM's disk to %d GB: %v\n", to, err)
	} else {
		vmDiskGrown(ctx, out, cur, to)
	}
	if err := vmOps.boot(ctx, out); err != nil {
		fmt.Fprintf(out, "takt: starting the Linux VM again: %v\n", err)
		return
	}
	if free, size, err := vmOps.read(ctx); err == nil {
		saveVMDisk(free, size)
	}
}

// linuxVMJobRunning says whether a job (or a pass) runs in the VM now.
func linuxVMJobRunning() bool {
	entries, _ := os.ReadDir(filepath.Join(linuxVMStateDir(), "jobs"))
	for _, e := range entries {
		if markerAlive(filepath.Join(linuxVMStateDir(), "jobs", e.Name())) {
			return true
		}
	}
	return false
}

// loadVMDiskGrowing is the growth under way, when the process doing it
// still runs.
func loadVMDiskGrowing() (vmDiskGrowth, bool) {
	b, err := os.ReadFile(filepath.Join(linuxVMStateDir(), "growing.json"))
	if err != nil {
		return vmDiskGrowth{}, false
	}
	var g vmDiskGrowth
	if json.Unmarshal(b, &g) != nil || g.PID <= 0 || g.To <= 0 || syscall.Kill(g.PID, 0) != nil {
		return vmDiskGrowth{}, false
	}
	return g, true
}

// stopLinuxVMForGrowth stops the VM and waits until Tart says it stopped,
// since Tart grows only a stopped VM's disk.
func stopLinuxVMForGrowth(ctx context.Context) error {
	_, _ = tart(ctx, "stop", LinuxVMName) // a clean shutdown first
	stopLinuxVM()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := tart(ctx, "get", LinuxVMName, "--format", "json")
		if err == nil && !parseTartGet(out).Running {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the VM didn't stop within 2 minutes")
		}
		time.Sleep(2 * time.Second)
	}
}

// grownDiskGB is the size a VM disk of cur GB grows to: half again, in
// steps of 10 GB.
func grownDiskGB(cur int) int {
	return (cur*3/2 + 9) / 10 * 10
}

// planVMDiskGrowth is the size to grow a VM disk of cur GB to, or cur
// when the host disk (free and size bytes) wouldn't keep keepFreePercent
// free once the VM fills the new space.
func planVMDiskGrowth(cur int, hostFree, hostSize uint64) int {
	to := grownDiskGB(cur)
	extra := uint64(to-cur) << 30
	if hostFree < extra || (hostFree-extra)*100 < hostSize*keepFreePercent {
		return cur
	}
	return to
}

// tartDiskGB is the Linux VM's disk size in GB as Tart sets it, or 0.
func tartDiskGB(ctx context.Context) int {
	out, err := tart(ctx, "get", LinuxVMName, "--format", "json")
	if err != nil {
		return 0
	}
	return parseTartGet(out).Disk
}

// tartVM is what `tart get <vm> --format json` says of a VM: its disk in
// GB as set, and whether it runs.
type tartVM struct {
	Disk    int  `json:"Disk"`
	Running bool `json:"Running"`
}

func parseTartGet(out string) tartVM {
	var v tartVM
	_ = json.Unmarshal([]byte(out), &v)
	return v
}

func linuxVMAnswers(ctx context.Context) bool {
	ectx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	_, err := tart(ectx, "exec", LinuxVMName, "true")
	return err == nil
}

// startLinuxVMAgent runs `tart run` in a LaunchAgent of its own, so the VM
// outlives worker restarts mid-job; stopping the VM boots the agent out.
//
// On a system install the worker is a LaunchDaemon of Takt's account, which
// has no GUI domain to put an agent in: it starts `tart run --no-graphics`
// as a session of its own (launchd ends only the daemon's process group, so
// the VM outlives a worker restart), its pid in the VM's state folder.
func startLinuxVMAgent() error {
	if _, sys := paths.SystemInstall(); sys {
		return startLinuxVMDetached()
	}
	home, _ := os.UserHomeDir()
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string><string>run</string><string>--no-graphics</string><string>--dir=%s:%s</string><string>%s</string></array>
  <key>RunAtLoad</key><true/>
  <key>StandardOutPath</key><string>%s/Library/Logs/takt-linux-vm.log</string>
  <key>StandardErrorPath</key><string>%s/Library/Logs/takt-linux-vm.log</string>
</dict>
</plist>
`, linuxVMAgent, tartBin(), vmShareTag, paths.CacheDir(), LinuxVMName, home, home)
	path := filepath.Join(home, "Library", "LaunchAgents", linuxVMAgent+".plist")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
		return err
	}
	if err := launchd.Reload(fmt.Sprintf("gui/%d", os.Getuid()), linuxVMAgent, path); err != nil {
		return fmt.Errorf("starting the VM: %v", err)
	}
	return nil
}

func linuxVMPidFile() string { return filepath.Join(linuxVMStateDir(), "tart.pid") }

func startLinuxVMDetached() error {
	_ = os.MkdirAll(linuxVMStateDir(), 0o755)
	log, err := os.OpenFile(filepath.Join(linuxVMStateDir(), "vm.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(tartBin(), "run", "--no-graphics", "--dir="+vmShareTag+":"+paths.CacheDir(), LinuxVMName)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the VM: %w", err)
	}
	_ = os.WriteFile(linuxVMPidFile(), []byte(fmt.Sprint(cmd.Process.Pid)), 0o644)
	go func() { _ = cmd.Wait() }() // reaped while this worker lives
	return nil
}

// linuxVMProcessUp says whether the Linux VM's `tart run` is up.
func linuxVMProcessUp() bool {
	if _, sys := paths.SystemInstall(); sys {
		return markerAlive(linuxVMPidFile())
	}
	return exec.Command("launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), linuxVMAgent)).Run() == nil
}

func stopLinuxVM() {
	if _, sys := paths.SystemInstall(); sys {
		_ = exec.Command(tartBin(), "stop", LinuxVMName).Run()
		_ = os.Remove(linuxVMPidFile())
		return
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain+"/"+linuxVMAgent).Run()
}

// provisionLinuxVM mounts the shared cache at the Mac's own path, points
// the coordinator's name at its address, and installs Docker and this
// takt build when they're missing. It's quick when all is in place.
func provisionLinuxVM(ctx context.Context, out io.Writer, canary bool) error {
	cache := paths.CacheDir()
	var hostsLine string
	if cfg, err := loadLinkConfig(); err == nil {
		if u, err := url.Parse(cfg.URL); err == nil {
			if ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", u.Hostname()); err == nil && len(ips) > 0 {
				hostsLine = ips[0].String() + " " + u.Hostname() + " # takt"
			}
		}
	}
	script := provisionScript(cache, hostsLine, model.BuildVersion)
	if o, err := vmExec(ctx, LinuxVMName, script); err != nil {
		return fmt.Errorf("provisioning: %v %s", err, lastLines(o, 3))
	}
	// A canary runner is the staged build: it installs itself beside the
	// VM's live takt, from the staged folder, never over it.
	bin, versionFile := vmTaktBin, "/usr/local/lib/takt.version"
	if canary {
		bin, versionFile = vmTaktBin+"-canary", "/usr/local/lib/takt-canary.version"
	}
	if o, _ := vmExec(ctx, LinuxVMName, "cat "+versionFile+" 2>/dev/null"); strings.TrimSpace(o) != model.BuildVersion {
		// The Mac gets the build and the VM copies it from the cache it
		// shares, at the Mac's own path: the VM's 127.0.0.1 is the VM, not
		// a coordinator on this Mac (vmbuild.go).
		get, err := linkGetter()
		if err != nil {
			return err
		}
		staged, err := stageVMBuild(ctx, get, linuxVMStateDir(), runtime.GOARCH, model.BuildVersion, canary)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "takt: installing takt %s in the Linux VM\n", model.BuildVersion)
		// Jobs that start together on a Mac install at once: each into a
		// copy of its own, one at a time under a lock in the VM, again
		// only if another hasn't meanwhile, renamed into place so a takt
		// that runs is never written over, and with the VM's free space
		// checked first (three canary jobs once all failed with curl's
		// "Failure writing output" on one shared /tmp/takt.new).
		script := vmInstallScript(staged, model.BuildVersion, versionFile, bin)
		if o, err := vmExec(ctx, LinuxVMName, script); err != nil {
			return fmt.Errorf("installing takt: %v %s", err, lastLines(o, 3))
		}
	}
	return nil
}

// provisionScript is the idempotent setup run in the VM on every boot.
func provisionScript(cache, hostsLine, version string) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	fmt.Fprintf(&b, "sudo mkdir -p %s\n", vmShareMount)
	fmt.Fprintf(&b, "mountpoint -q %s || sudo mount -t virtiofs com.apple.virtio-fs.automount %s\n", vmShareMount, vmShareMount)
	// The checkout lives at the Mac's path; make that path the share here.
	fmt.Fprintf(&b, "sudo mkdir -p %s\n", shellQuote(filepath.Dir(cache)))
	fmt.Fprintf(&b, "[ -L %[1]s ] || sudo ln -sfn %[2]s %[1]s\n", shellQuote(cache), shellQuote(vmShareMount+"/"+vmShareTag))
	if hostsLine != "" {
		fmt.Fprintf(&b, "sudo sed -i '/# takt$/d' /etc/hosts && echo %s | sudo tee -a /etc/hosts >/dev/null\n", shellQuote(hostsLine))
	}
	b.WriteString(`if ! command -v docker >/dev/null || ! docker compose version >/dev/null 2>&1; then
  export DEBIAN_FRONTEND=noninteractive
  sudo apt-get update -q >/dev/null
  sudo apt-get install -yq docker.io docker-compose-v2 docker-buildx git curl >/dev/null
fi
# A disk Tart grew: grow the root partition and its ext4 into it.
root=$(findmnt -no SOURCE / 2>/dev/null || true)
if [ -n "$root" ] && [ "$(findmnt -no FSTYPE / 2>/dev/null || true)" = ext4 ] && command -v growpart >/dev/null; then
  part=/sys/class/block/$(basename "$root")
  if [ -f "$part/partition" ]; then
    # growpart says NOCHANGE once the partition fills the disk (cloud-init
    # may have grown it at boot); resize2fs then still fills the partition.
    sudo growpart "/dev/$(basename "$(readlink -f "$part/..")")" "$(cat "$part/partition")" >/dev/null 2>&1 || true
    sudo resize2fs "$root" >/dev/null 2>&1 || true
  fi
fi
sudo systemctl start docker
sudo chmod 666 /var/run/docker.sock
# Ubuntu lets only AppArmor-profiled programs create user namespaces;
# Bubblewrap and Chromium sandboxes in jobs need them.
if [ "$(sysctl -n kernel.apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ]; then
  echo kernel.apparmor_restrict_unprivileged_userns=0 | sudo tee /etc/sysctl.d/60-takt-userns.conf >/dev/null
  sudo sysctl -q --system
fi
`)
	return b.String()
}

// markerAlive says whether the process a job marker names still runs.
func markerAlive(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false // an old marker without a process
	}
	return syscall.Kill(pid, 0) == nil
}

// stopIdleLinuxVM stops the VM once no job has used it for LinuxVMIdle.
// Job marks older than a day are leftovers of a crashed worker.
func stopIdleLinuxVM() {
	if runtime.GOOS != "darwin" {
		return
	}
	dir := linuxVMStateDir()
	entries, _ := os.ReadDir(filepath.Join(dir, "jobs"))
	for _, e := range entries {
		path := filepath.Join(dir, "jobs", e.Name())
		if markerAlive(path) {
			return // a job is running in it
		}
		_ = os.Remove(path)
	}
	info, err := os.Stat(filepath.Join(dir, "last-active"))
	if err != nil || time.Since(info.ModTime()) < LinuxVMIdle {
		return
	}
	if !linuxVMProcessUp() {
		return // not running
	}
	fmt.Fprintf(os.Stderr, "takt worker: stopping the Linux VM after %s without jobs\n", LinuxVMIdle)
	stopLinuxVM()
}

// runVMContainer is `takt worker vm-container` inside the Linux VM: it runs
// one container job the host handed over on stdin. A Mac shares its
// checkout into the VM; a Windows machine names its mirror instead, and
// the job is checked out here, on the VM's own disk, and its artifacts
// copied back.
func runVMContainer() int {
	var vr vmJobRequest
	raw, err := io.ReadAll(os.Stdin)
	if err != nil || json.Unmarshal(raw, &vr) != nil {
		fmt.Fprintln(os.Stderr, "worker vm-container: invalid request on stdin")
		return 2
	}
	ctx := context.Background()
	if t := vr.Request.TimeoutSec; t > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(t)*time.Second)
		defer cancel()
	}
	res := runVMJob(ctx, vr, joblog.Notes(os.Stderr))
	_ = json.NewEncoder(os.Stdout).Encode(res)
	return 0
}

// runVMJob runs vr's job in its container, checking it out first when the
// host named its mirror, and copies its artifacts back after.
func runVMJob(ctx context.Context, vr vmJobRequest, out io.Writer) ExecResult {
	ownedVM = true
	if why := vmJobDiskRefusal(ctx, out); why != "" {
		return vr.Request.withoutRoom(why)
	}
	req := vr.Request
	if req.Registry != nil {
		// The host's coordinator on 127.0.0.1 is the host, through the
		// gateway, not this VM's own loopback (vmbuild.go).
		acc := vmRegistryAccess(*req.Registry, defaultGateway())
		req.Registry = &acc
	}
	req.objectsDir, req.withObjects = vr.ObjectsDir, vr.WithObjects
	repoRoot := vr.RepoRoot
	if vr.Mirror != "" {
		// The repositories it builds against (--with) come from their
		// mirrors beside the job's own.
		root, checkout, objects, err := checkoutJob("", req, vr.Mirror, true, out)
		if err != nil {
			return ExecResult{ExitCode: 1, InfraError: "git checkout in the Linux VM: " + err.Error()}
		}
		defer os.RemoveAll(root) // the VM's disk keeps no checkouts; artifacts go back first
		repoRoot, req.objectsDir, req.withObjects = checkout, objects[0], objects[1:]
		req.WorkDir = jobWorkDir(checkout, req.WorkSubdir)
	}
	res := runInContainerFn(ctx, req, repoRoot, out)
	if vr.ArtifactsTo != "" && len(req.Artifacts) > 0 {
		// Patterns are from the job's root, as the coordinator collects them.
		if n, err := copyArtifacts(jobRootOf(repoRoot, req), vr.ArtifactsTo, req.Artifacts); err != nil {
			fmt.Fprintf(out, "takt: copying artifacts out of the Linux VM: %v\n", err)
		} else if n > 0 {
			fmt.Fprintf(out, "takt: copied %d artifact file(s) out of the Linux VM\n", n)
		}
	}
	return res
}

// tartRoot runs a script as root in the Mac's Linux VM, for the clock
// (guestRun): the image's user has passwordless sudo.
func tartRoot(ctx context.Context, script string) (string, error) {
	return vmExec(ctx, LinuxVMName, "sudo -n sh -c "+shellQuote(script))
}

// runInContainerFn runs a job in its container; tests replace it.
var runInContainerFn = runInContainer

// A Mac's Linux VM shares its checkout; WSL is Windows' (linuxvm_windows.go).
func runContainerInWSL(context.Context, ExecRequest, io.Writer) ExecResult {
	return ExecResult{ExitCode: 1, InfraError: "WSL runs only on Windows"}
}

func probeLinuxVMHost(bool) *model.HostCheck { return nil }

// vmInstallScript installs the takt build at src, the one the Mac staged in
// the cache it shares with the Linux VM (stageVMBuild), in the VM as bin,
// recording version in versionFile.
func vmInstallScript(src, version, versionFile, bin string) string {
	return fmt.Sprintf(`set -e
exec 9>/tmp/takt-install.lock
flock 9
[ "$(cat %[3]s 2>/dev/null)" = %[2]s ] && exit 0
free=$(df -Pk /usr/local/bin | awk 'NR == 2 { print $4 }')
if [ "${free:-0}" -lt 262144 ]; then echo "the Linux VM's disk has $((${free:-0} / 1024)) MB free; takt needs 256 MB" >&2; exit 28; fi
sudo install -m 755 %[1]s %[4]s.new
sudo mv -f %[4]s.new %[4]s
echo %[2]s | sudo tee %[3]s >/dev/null`,
		shellQuote(src), shellQuote(version), versionFile, bin)
}

// vmDockerDisk is the free and total bytes of Docker's disk in this VM;
// tests replace it.
var vmDockerDisk = dockerDiskSpace

// vmTidyNow runs a pass in this VM; tests replace it.
var vmTidyNow = func(ctx context.Context, out io.Writer) {
	reportTidy(ctx, tidyMachineName(), tidyDisks(ctx, out, false))
}

// vmJobDiskRefusal runs in the VM before a job: with less than
// keepFreePercent of Docker's disk free it tidies first, and with less
// than vmMinFreePercent or vmDiskFloorBytes free after that it says
// why the job can't start here, so the job goes back to the queue rather
// than failing halfway through its build.
func vmJobDiskRefusal(ctx context.Context, out io.Writer) string {
	free, size, ok := vmDockerDisk(ctx)
	if !ok || free*100 >= size*keepFreePercent {
		return ""
	}
	fmt.Fprintf(out, "takt: the Linux VM has %s of %s free; tidying its disk first\n", fmtBytes(free), fmtBytes(size))
	vmTidyNow(ctx, out)
	if free, size, ok = vmDockerDisk(ctx); !ok || (free >= vmDiskFloorBytes && free*100 >= size*vmMinFreePercent) {
		return ""
	}
	return fmt.Sprintf("the Linux VM's disk has only %s of %s free after Takt removed what it could; the machine's note in takt status says how to give it more room", fmtBytes(free), fmtBytes(size))
}
