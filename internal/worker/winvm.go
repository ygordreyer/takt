package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// Windows-native jobs run like GitHub's hosted Windows runners: each in a
// fresh Windows 11 VM on a Linux KVM host, thrown away afterwards. The
// worker builds a base image itself (winimage.go), and each job boots a
// qcow2 overlay on it as a transient libvirt domain in the user's session
// (qemu:///session: no root daemon, no libvirt group), with user-mode
// networking that forwards a localhost port to the guest's OpenSSH. The job
// gets its checkout over that SSH connection, runs, streams its output and
// sends back its artifacts; then the domain is destroyed and the overlay
// deleted. A Windows host runs the same VMs from the same files as QEMU
// processes on the Windows Hypervisor Platform (winhv.go).

const (
	// MaxWindowsVMs is how many Windows VMs one host runs at a time.
	MaxWindowsVMs = 2

	// winJobPrefix names job VMs: takt-winvm-<job>-r<attempt>. A coordinator
	// from before reapers checked owners took takt-win-<job> VMs of another
	// coordinator on the machine for its own orphans; it doesn't know this name.
	winJobPrefix   = "takt-winvm-"
	winBuildPrefix = "takt-winbuild-" // the image build's VM
	winCheckPrefix = "takt-wincheck-" // the build's test boot
	winSetupPrefix = "takt-winsetup-" // a project image's setup VM

	// winImageFormat changes when an image built by an older Takt can't
	// serve jobs any more; such an image is rebuilt. 2: Windows 11 Pro, with
	// the boot task that starts a job's own worker.
	winImageFormat = 2

	// winMinFreeGB is what a build needs (model.WindowsImageMinFreeGB).
	winMinFreeGB = model.WindowsImageMinFreeGB
)

// windowsVMsWanted says whether this machine runs Windows VMs: it can
// (windowsVMsCapable) and they are on in its settings (capabilities.go).
func windowsVMsWanted() bool {
	return windowsVMsCapable() && windowsVMsOn()
}

// windowsImageDir is where the image lives: in Takt's cache directory
// (TAKT_CACHE_DIR moves it).
func windowsImageDir() string {
	return filepath.Join(paths.CacheDir(), "images", "windows")
}

// winImage is a built image: its directory holds disk.qcow2, vars.fd (the
// firmware's variables, with Windows' boot entry), the SSH key jobs log in
// with, and image.json.
type winImage struct {
	Format  int       `json:"format"`
	BuiltAt time.Time `json:"built_at"`
	Windows string    `json:"windows,omitempty"`  // what `ver` says
	ISO     string    `json:"iso,omitempty"`      // the ISO it was installed from
	Code    string    `json:"code"`               // the OVMF firmware it boots with
	HostKey string    `json:"host_key,omitempty"` // the guest's sshd key, which every clone shares
	BootSec float64   `json:"boot_sec,omitempty"` // a clone's boot until SSH answers

	Dir string `json:"-"`
	// Disk is a project's image on this one (winproject.go): a qcow2
	// overlay of its disk that job VMs boot from instead.
	Disk string `json:"-"`
}

func (w winImage) disk() string {
	if w.Disk != "" {
		return w.Disk
	}
	return filepath.Join(w.Dir, "disk.qcow2")
}
func (w winImage) vars() string { return filepath.Join(w.Dir, "vars.fd") }
func (w winImage) key() string  { return filepath.Join(w.Dir, "id_ed25519") }

// usable says whether jobs can run in w: an image of this Takt's format.
func (w *winImage) usable() bool {
	return w != nil && w.Format == winImageFormat
}

// currentWindowsImage reads the image dir/current points at, or nil.
func currentWindowsImage(dir string) *winImage {
	real, err := currentImageDir(dir)
	if err != nil {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(real, "image.json"))
	if err != nil {
		return nil
	}
	var w winImage
	if json.Unmarshal(raw, &w) != nil || w.BuiltAt.IsZero() {
		return nil
	}
	w.Dir = real
	if _, err := os.Stat(w.disk()); err != nil {
		return nil
	}
	return &w
}

// currentImageDir is the image dir/current names: a symlink to it, or on
// Windows, where a symlink needs an administrator, a file holding its path
// relative to dir.
func currentImageDir(dir string) (string, error) {
	p := filepath.Join(dir, "current")
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
		raw, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		rel := filepath.FromSlash(strings.TrimSpace(string(raw)))
		if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
			return "", fmt.Errorf("%s names no image", p)
		}
		return filepath.Join(dir, rel), nil
	}
	return filepath.EvalSymlinks(p)
}

// pointCurrent makes dir/current name the image in dir/images/stamp.
func pointCurrent(dir, stamp string) error {
	tmp := filepath.Join(dir, "current.tmp")
	_ = os.Remove(tmp)
	var err error
	if runtime.GOOS == "windows" {
		err = os.WriteFile(tmp, []byte("images/"+stamp+"\n"), 0o644)
	} else {
		err = os.Symlink(filepath.Join("images", stamp), tmp)
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "current"))
}

// winBuildState is how far an image build got, in dir/build.json; the
// build is running while it holds dir/build.lock.
type winBuildState struct {
	Phase    string    `json:"phase,omitempty"` // downloading, installing, setting up, checking
	What     string    `json:"what,omitempty"`  // what it downloads: "Windows", "virtio drivers"
	Done     int64     `json:"done,omitempty"`  // bytes downloaded, or written to the disk while installing
	Total    int64     `json:"total,omitempty"`
	Error    string    `json:"error,omitempty"`
	FailedAt time.Time `json:"failed_at,omitempty"`
	Failures int       `json:"failures,omitempty"` // in a row; the next try waits longer each time
	NextTry  time.Time `json:"next_try,omitempty"`
	Updated  time.Time `json:"updated"`
}

func (s winBuildState) progress() (string, int) {
	switch s.Phase {
	case "downloading":
		what := strings.TrimSpace("downloading " + s.What)
		if s.What == winPullWhat && s.Total > 0 {
			// A pull says how much of the image is here, as the job
			// waiting for it does.
			pct := int(s.Done * 100 / s.Total)
			return fmt.Sprintf("%s: %s of %s", what, humanGB(s.Done), humanBytes(s.Total)), pct
		}
		if s.Total > 0 {
			pct := int(s.Done * 100 / s.Total)
			return fmt.Sprintf("%s %d%% of %s", what, pct, humanBytes(s.Total)), pct
		}
		return what, 0
	case "installing":
		if s.Done > 0 {
			return fmt.Sprintf("installing Windows, %s written", humanBytes(s.Done)), 0
		}
		return "installing Windows", 0
	case "setting up":
		return "setting up Windows: Git, no sleep or updates", 0
	case "checking":
		return "starting a test VM from the new image", 0
	case "sharing":
		if s.Total > 0 {
			pct := int(s.Done * 100 / s.Total)
			return fmt.Sprintf("sharing the image with the other hosts %d%% of %s", pct, humanBytes(s.Total)), pct
		}
		return "compressing the image to share it", 0
	case "unpacking":
		return "unpacking the Windows image", 0
	}
	return "starting", 0
}

// winPullWhat is what a host downloads when it pulls the image.
const winPullWhat = "the Windows image"

// humanGB is n in GB with one decimal, the unit a pull's total is in.
func humanGB(n int64) string { return fmt.Sprintf("%.1f", float64(n)/(1<<30)) }

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", n/1024)
}

func readWinBuildState(dir string) winBuildState {
	var s winBuildState
	if raw, err := os.ReadFile(filepath.Join(dir, "build.json")); err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func writeWinBuildState(dir string, s winBuildState) {
	s.Updated = time.Now()
	raw, _ := json.Marshal(s)
	tmp := filepath.Join(dir, fmt.Sprintf("build.json.%d.tmp", os.Getpid()))
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, "build.json"))
	}
}

// winBuildRunning says whether a build holds dir/build.lock.
func winBuildRunning(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, "build.lock"), os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if !tryLockFile(f) {
		return true
	}
	unlockFile(f)
	return false
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

var (
	winHostMu   sync.Mutex
	winHostAt   time.Time
	winHostItm  model.ReadyItem
	winHostBad  bool
	winHostDone bool
)

// windowsHostProblem is what this host still needs for Windows VMs
// (hostWindowsVMProblem), checked at most every half minute.
func windowsHostProblem() (model.ReadyItem, bool) {
	winHostMu.Lock()
	defer winHostMu.Unlock()
	if winHostDone && time.Since(winHostAt) < 30*time.Second {
		return winHostItm, winHostBad
	}
	winHostItm, winHostBad = hostWindowsVMProblem()
	winHostAt, winHostDone = time.Now(), true
	return winHostItm, winHostBad
}

// inWindowsVM says whether a Windows host runs req in a VM rather than
// natively: its project declares what its Windows jobs need (takt.yml
// windows), or it asks for windows-vm.
func inWindowsVM(req ExecRequest) bool {
	n := model.Needs{Features: req.Features}
	return n.RequiresWindowsVM(req.WindowsSetup != "" || len(req.WindowsEnv) > 0)
}

// winDomain is a Windows VM as libvirt runs it.
type winDomain struct {
	Name      string
	Cores     int
	MemMB     int
	Disk      string
	DiskCache string // "unsafe" for a job's throwaway overlay
	Code      string // OVMF firmware
	Vars      string // this VM's copy of the firmware's variables
	CDROMs    []string
	DiskFirst bool // boot the disk, with the discs only for reading (a job's join disc)
	SSHPort   int  // the guest's port 22 on 127.0.0.1
}

// XML is the domain's libvirt definition: q35 with UEFI, Hyper-V
// enlightenments (Windows runs much faster with them), a virtio disk, the
// install discs on SATA, and user-mode networking with the SSH port
// forwarded to localhost only. The clock is UTC, as is Windows' time zone
// in the image (the answer file sets it). The NIC is an e1000e, which Windows drives
// without extra drivers: jobs only need outbound traffic, through QEMU.
// It sits in slot 0x10 of the root bus: left to QEMU it took slot 1,
// which libvirt gives the VGA card.
func (d winDomain) XML() string {
	esc := xmlEscape
	var b strings.Builder
	fmt.Fprintf(&b, `<domain type='kvm' xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'>
  <name>%s</name>
  <memory unit='MiB'>%d</memory>
  <vcpu>%d</vcpu>
  <os>
    <type arch='x86_64' machine='q35'>hvm</type>
    <loader readonly='yes' type='pflash'>%s</loader>
    <nvram>%s</nvram>
  </os>
  <features>
    <acpi/>
    <apic/>
    <hyperv mode='custom'>
      <relaxed state='on'/>
      <vapic state='on'/>
      <spinlocks state='on' retries='8191'/>
      <vpindex state='on'/>
      <synic state='on'/>
      <stimer state='on'/>
      <reset state='on'/>
      <frequencies state='on'/>
    </hyperv>
    <vmport state='off'/>
  </features>
  <cpu mode='host-passthrough' check='none' migratable='off'>
    <topology sockets='1' dies='1' cores='%d' threads='1'/>
  </cpu>
  <clock offset='utc'>
    <timer name='rtc' tickpolicy='catchup'/>
    <timer name='pit' tickpolicy='delay'/>
    <timer name='hpet' present='no'/>
    <timer name='hypervclock' present='yes'/>
  </clock>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>destroy</on_crash>
  <pm>
    <suspend-to-mem enabled='no'/>
    <suspend-to-disk enabled='no'/>
  </pm>
  <devices>
`, esc(d.Name), d.MemMB, d.Cores, esc(d.Code), esc(d.Vars), d.Cores)
	cache := d.DiskCache
	if cache == "" {
		cache = "writeback"
	}
	diskBoot := 1
	if len(d.CDROMs) > 0 && !d.DiskFirst {
		diskBoot = 2 // the install disc boots first; once Windows is on the disk, the disc's prompt times out to it
	}
	fmt.Fprintf(&b, `    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' cache='%s' discard='unmap'/>
      <source file='%s'/>
      <target dev='vda' bus='virtio'/>
      <boot order='%d'/>
    </disk>
`, cache, esc(d.Disk), diskBoot)
	for i, iso := range d.CDROMs {
		boot := ""
		if i == 0 && !d.DiskFirst {
			boot = "\n      <boot order='1'/>"
		}
		fmt.Fprintf(&b, `    <disk type='file' device='cdrom'>
      <driver name='qemu' type='raw'/>
      <source file='%s'/>
      <target dev='sd%c' bus='sata'/>
      <readonly/>%s
    </disk>
`, esc(iso), 'a'+i, boot)
	}
	fmt.Fprintf(&b, `    <graphics type='vnc' autoport='yes' listen='127.0.0.1'/>
    <video>
      <model type='vga'/>
    </video>
    <memballoon model='none'/>
  </devices>
  <qemu:commandline>
    <qemu:arg value='-netdev'/>
    <qemu:arg value='user,id=taktnet,hostfwd=tcp:127.0.0.1:%d-:22'/>
    <qemu:arg value='-device'/>
    <qemu:arg value='e1000e,netdev=taktnet,bus=pcie.0,addr=0x10'/>
  </qemu:commandline>
</domain>
`, d.SSHPort)
	return b.String()
}

// overlayArgs are qemu-img's arguments for a job's disk: a qcow2 overlay
// that reads from the image and keeps the job's writes, deleted after it.
func overlayArgs(base, overlay string) []string {
	return []string{"create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", base, overlay}
}

// winJobDomain names a job's VM; the reaper reads the job back from it.
func winJobDomain(jobID string, attempt int) string {
	return winJobPrefix + AttemptKey(jobID, attempt)
}

// winJobOfDomain is the job a VM name belongs to, or "".
func winJobOfDomain(name string) string {
	rest, ok := strings.CutPrefix(name, winJobPrefix)
	if !ok {
		return ""
	}
	job, _, _ := splitAttemptKey(rest)
	return job
}

// winAttemptOfDomain is the job attempt a VM name belongs to.
func winAttemptOfDomain(name string) (job string, attempt int, ok bool) {
	rest, ok := strings.CutPrefix(name, winJobPrefix)
	setup := false
	if !ok {
		// A setup VM building a project's image for a job attempt.
		if rest, ok = strings.CutPrefix(name, winSetupPrefix); !ok {
			return "", 0, false
		}
		setup = true
	}
	i := strings.LastIndex(rest, "-r")
	if i <= 0 || setup && !coordinatorJobID.MatchString(rest[:i]) {
		return "", 0, false // a setup VM without a job (windows-run's) is its build's own
	}
	n, err := strconv.Atoi(rest[i+2:])
	return rest[:i], n, err == nil && n >= 0
}

// stopSetupVM destroys the setup VM a job attempt started, if any. The
// half-built disk stays for the next build of that image to replace.
func stopSetupVM(jobID string, attempt int) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = winHV.Destroy(ctx, winSetupDomain(jobID, attempt))
}

// freeLocalPort picks a free TCP port on 127.0.0.1 for a VM's SSH.
func freeLocalPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// winVM is a running Windows VM of Takt's.
type winVM struct {
	name string
	dir  string
	port int
}

// startWinVM boots a fresh VM from img: an overlay and a firmware variables
// copy in dir, a VM named name (a transient libvirt domain on Linux, whose
// scope is in takt-jobs.slice, whose weights carry Interactive mode; a QEMU
// process on Windows). stop destroys it and deletes dir.
// cdroms are discs it gets (a job's join disc).
func startWinVM(ctx context.Context, img winImage, name, dir string, cores, memMB int, cdroms []string) (*winVM, error) {
	return bootWinVM(ctx, img, name, dir, filepath.Join(dir, "disk.qcow2"), "unsafe", cores, memMB, cdroms)
}

// bootWinVM is startWinVM with the overlay at overlay (outside dir when it
// should outlive the VM, as a project image's does) and the disk cache
// given: "unsafe" for a job's throwaway disk, "writeback" for one kept.
func bootWinVM(ctx context.Context, img winImage, name, dir, overlay, cache string, cores, memMB int, cdroms []string) (*winVM, error) {
	_ = winHV.Destroy(context.Background(), name) // left by an earlier try
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	vm := &winVM{name: name, dir: dir}
	if out, err := qemuImgCmd(ctx, overlayArgs(img.disk(), overlay)...).CombinedOutput(); err != nil {
		vm.stop()
		return nil, fmt.Errorf("qemu-img: %v: %s", err, strings.TrimSpace(string(out)))
	}
	vars := filepath.Join(dir, "vars.fd")
	if err := copyVMFile(img.vars(), vars); err != nil {
		vm.stop()
		return nil, err
	}
	code := img.Code
	if !fileExists(code) {
		// The firmware moved since the image came (QEMU for Windows
		// reinstalled elsewhere, say): boot this host's.
		if c, _, ok := findOVMF(); ok {
			code = c
		}
	}
	var lastErr error
	for try := 0; try < 3; try++ { // a port another process took between picking and binding
		port, err := freeLocalPort()
		if err != nil {
			vm.stop()
			return nil, err
		}
		d := winDomain{Name: name, Cores: cores, MemMB: memMB, Disk: overlay, DiskCache: cache, Code: code, Vars: vars, SSHPort: port, CDROMs: cdroms, DiskFirst: true}
		if lastErr = winHV.Start(ctx, d, dir); lastErr == nil {
			vm.port = port
			return vm, nil
		}
	}
	vm.stop()
	return nil, lastErr
}

func (vm *winVM) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = winHV.Destroy(ctx, vm.name)
	_ = os.RemoveAll(vm.dir)
	_ = os.Remove(winJoinDisc(vm.dir))
}

func copyVMFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// runWindowsJob checks the snapshot out and runs the job in a fresh
// Windows VM.
func runWindowsJob(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if !windowsVMsWanted() {
		return ExecResult{ExitCode: 1, InfraError: "Windows VMs are off here, or this machine can't run them"}
	}
	dir := windowsImageDir()
	img := currentWindowsImage(dir)
	if !img.usable() {
		return ExecResult{ExitCode: 1, InfraError: "this machine's Windows image isn't ready"}
	}
	markUsed(filepath.Join(dir, "last-used"))
	if err := req.launch(ctx); err != nil {
		return refusedLaunch(err)
	}
	if req.WindowsSetup != "" || len(req.WindowsEnv) > 0 {
		pimg, _, err := ensureWinProjectImage(ctx, dir, *img, winProjectSpec{Project: req.Project, Setup: req.WindowsSetup, Env: req.WindowsEnv,
			Host: tidyMachineName(), Cores: req.Cores, MemMB: req.MemMB}, out)
		var se *WinSetupError
		if errors.As(err, &se) {
			return ExecResult{ExitCode: 1, FailReason: se.Error()}
		}
		if err != nil {
			return ExecResult{ExitCode: 1, InfraError: "the project's Windows image: " + err.Error()}
		}
		img = &pimg
	}
	root, _, _, err := checkoutJob("", req, req.RemoteGitURL, true, out)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "git checkout: " + err.Error()}
	}
	return runInWindowsVM(ctx, *img, filepath.Join(dir, "jobs"), req, root, out)
}

// runInWindowsVM runs req in a fresh VM from img, with checkout as its
// work tree, and copies the artifacts it declared back into checkout.
func runInWindowsVM(ctx context.Context, img winImage, jobsDir string, req ExecRequest, checkout string, out io.Writer) ExecResult {
	start := time.Now()
	cores, mem := req.Cores, req.MemMB
	if cores < 2 {
		cores = 2
	}
	if mem < 4096 {
		mem = 4096 // Windows 11 needs 4 GB
	}
	name := winJobDomain(req.JobID, req.Attempt)
	fmt.Fprintf(out, "takt: starting a Windows VM (%d cores, %s) from the image built %s\n", cores, formatMemCap(mem), img.BuiltAt.Local().Format("2 Jan"))
	prepareJobSlices(req.Interactive)
	vm, err := startWinVM(ctx, img, name, filepath.Join(jobsDir, name), cores, mem, nil)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "Windows VM: " + err.Error()}
	}
	defer vm.stop()
	cl, err := waitWinSSH(ctx, vm.port, img.key(), img.HostKey, 5*time.Minute, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ExecResult{ExitCode: 124, InfraError: "timeout"}
		}
		return ExecResult{ExitCode: 1, InfraError: "Windows VM didn't answer over SSH within 5 minutes: " + err.Error()}
	}
	defer cl.Close()
	fmt.Fprintf(out, "takt: Windows is up after %.0fs; copying the checkout in\n", time.Since(start).Seconds())

	// The job runs where it was submitted from, within the repository.
	sub := ""
	if s := filepath.ToSlash(filepath.Clean(req.WorkSubdir)); req.WorkSubdir != "" && s != "." && !filepath.IsAbs(s) && s != ".." && !strings.HasPrefix(s, "../") {
		sub = s
	}
	// checkout is the job's root: with repositories it builds against
	// (--with), its own checkout is at RepoPath in it, and each of them at
	// its place.
	repos := []winRepo{{dir: checkout, baseBranch: req.BaseBranch}}
	if own := jobRepoRoot(checkout, req); own != checkout {
		repos[0] = winRepo{dir: own, place: req.RepoPath, baseBranch: req.BaseBranch}
		sub = path.Join(req.RepoPath, sub)
	}
	for _, w := range req.With {
		repos = append(repos, winRepo{dir: hostJoin(checkout, w.Path), place: w.Path})
	}
	places := make([]string, 0, len(repos))
	for _, r := range repos {
		places = append(places, r.place)
	}
	env := append(slices.Clone(req.Env), withEnv(req, `C:\w`, winJoin)...)
	script := winJobScript(env, places, sub, req.PrepareCmd, winCommandLine(req.Command))
	if err := shipToWindows(ctx, cl, repos, script); err != nil {
		if ctx.Err() != nil {
			return ExecResult{ExitCode: 124, InfraError: "timeout"}
		}
		return ExecResult{ExitCode: 1, InfraError: "copy the checkout into the Windows VM: " + err.Error()}
	}
	prepSec := time.Since(start).Seconds()
	fmt.Fprintf(out, "takt: running in a Windows VM (%d cores, %s)\n", cores, formatMemCap(mem))

	runStart := time.Now()
	code, err := winRun(ctx, cl, `powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File C:\takt\job.ps1`, nil, joblog.Own(out))
	res := ExecResult{ExitCode: code, PrepareSec: prepSec, RunSec: time.Since(runStart).Seconds()}
	if ctx.Err() == context.DeadlineExceeded {
		return ExecResult{ExitCode: 124, InfraError: "timeout", PrepareSec: prepSec}
	}
	if err != nil {
		res.ExitCode = 1
		res.InfraError = "Windows VM: " + err.Error()
		return res
	}
	if len(req.Artifacts) > 0 {
		if n, err := fetchWindowsArtifacts(ctx, cl, req.Artifacts, checkout); err != nil {
			fmt.Fprintf(out, "takt: couldn't copy the artifacts out of the Windows VM: %v\n", err)
		} else if n > 0 {
			fmt.Fprintf(out, "takt: copied %d artifact(s) out of the Windows VM\n", n)
		}
	}
	return res
}

// ReapWindowsVMs destroys the Windows VMs of job attempts reapable accepts
// (ones the coordinator no longer runs) and deletes their overlays, join
// discs and runtime directories, including those a worker restart or a
// host reboot left behind. Tests set it to nil.
var ReapWindowsVMs = func(reapable func(job string, attempt int) bool) {
	// Capable, not wanted: a job's VM outlives Windows VMs being turned off.
	if !windowsVMsCapable() || os.Getenv("TAKT_WINDOWS_VMS") == "off" || !winHV.Usable() {
		return
	}
	dir := windowsImageDir()
	reapWindowsVMs(reapable, filepath.Join(dir, "jobs"))
}

func reapWindowsVMs(reapable func(job string, attempt int) bool, jobsDir string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var reaped []string
	running := map[string]bool{}
	if names, err := winHV.List(ctx); err == nil {
		for _, name := range names {
			running[name] = true
		}
	} else {
		return nil // can't tell what runs; touch nothing
	}
	names := make([]string, 0, len(running))
	for n := range running {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		job, attempt, ok := winAttemptOfDomain(name)
		if key, keyed := strings.CutPrefix(name, winSetupPrefix); keyed && !ok {
			// A setup VM named by its image (an older build's, or
			// windows-run's): it goes once no build holds the image's lock,
			// as a build that ended with its process left it running.
			pdir := filepath.Join(filepath.Dir(jobsDir), "projects", key)
			if key == filepath.Base(key) && fileExists(pdir) && !winProjectLocked(pdir) {
				if err := winHV.Destroy(ctx, name); err == nil {
					reaped = append(reaped, name)
				}
				_ = os.Remove(filepath.Join(pdir, "disk-building.qcow2"))
				_ = os.RemoveAll(filepath.Join(pdir, "vm"))
			}
			continue
		}
		if !ok || !reapable(job, attempt) {
			continue
		}
		if err := winHV.Destroy(ctx, name); err == nil {
			reaped = append(reaped, name)
		}
		removeWinJobFiles(jobsDir, name, job, attempt)
	}
	entries, _ := os.ReadDir(jobsDir)
	for _, e := range entries {
		name := strings.TrimSuffix(strings.TrimSuffix(e.Name(), "-join.iso"), "-join")
		job, attempt, ok := winAttemptOfDomain(name)
		if !ok || running[name] {
			continue // a running VM is reaped above, or is a `takt worker windows-run`'s, which cleans up after itself
		}
		if coordinatorJobID.MatchString(job) && !reapable(job, attempt) {
			continue
		}
		removeWinJobFiles(jobsDir, name, job, attempt)
	}
	return reaped
}

// removeWinJobFiles deletes what a job VM leaves on its host: its overlay
// directory, its join disc and, for a coordinator's job, its attempt's
// runtime directory.
func removeWinJobFiles(jobsDir, name, job string, attempt int) {
	_ = os.RemoveAll(filepath.Join(jobsDir, name))
	_ = os.Remove(winJoinDisc(filepath.Join(jobsDir, name)))
	_ = os.RemoveAll(filepath.Join(jobsDir, name) + "-join")
	if coordinatorJobID.MatchString(job) {
		_ = os.RemoveAll(JobRuntimeDir(job, attempt))
	}
}

var errWinBuildRunning = errors.New("a Windows image build is already running")
