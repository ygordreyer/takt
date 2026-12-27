package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"takt.now/takt/internal/forward"
	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/registry"
	"takt.now/takt/internal/secrets"
)

// ExecRequest is passed to `takt worker exec` as JSON on stdin or in-process.
type ExecRequest struct {
	wrapper                    []string // the program and first arguments its processes start through (jobWrapper)
	startWith                  []string // what waits for the permission in the job's own process (starter)
	sandboxHelper, sandboxRoot string
	sandboxObjects             []string
	NativeMac                  bool     `json:"native_mac,omitempty"`
	JobID                      string   `json:"job_id"`
	Attempt                    int      `json:"attempt,omitempty"`
	Features                   []string `json:"features,omitempty"`       // what the job asked for (picks a macOS VM image)
	CanaryVersion              string   `json:"canary_version,omitempty"` // run with this staged build (deploy canary)
	// Owner names the coordinator that started the attempt (its
	// CoordinatorID). It is kept in req.json, so a coordinator's reaper
	// leaves alone the jobs another coordinator on the machine started.
	Owner      string `json:"owner,omitempty"`
	Command    string `json:"command"`
	WorkDir    string `json:"work_dir,omitempty"`
	WorkSubdir string `json:"work_subdir,omitempty"`
	Cores      int    `json:"cores"`
	MemMB      int    `json:"mem_mb"`
	// MemLimitMB is where a native macOS or Windows job is stopped, when
	// that isn't MemMB: past MemMB it may grow up to it while the machine
	// keeps MemKeepMB free (memgrowth.go).
	MemLimitMB int `json:"mem_limit_mb,omitempty"`
	MemKeepMB  int `json:"mem_keep_mb,omitempty"`
	// MemSafetyMB is really free there whatever the person's programs use.
	MemSafetyMB int `json:"mem_safety_mb,omitempty"`
	// MemOrigin says how the job got its cap MemMB (MemDefault, MemLearned,
	// MemAsked; "" unknown), and MemAskedMB what it asked with --mem, so a
	// job stuck at its cap can say why it had that cap.
	MemOrigin    string         `json:"mem_origin,omitempty"`
	MemAskedMB   int            `json:"mem_asked_mb,omitempty"`
	SidecarMemMB int            `json:"sidecar_mem_mb,omitempty"` // cap for each compose sidecar that sets no limit
	Priority     model.Priority `json:"priority"`
	// Interactive: someone uses this machine (its Interactive mode), so the job runs
	// at the lowest CPU and IO priority and never slows them down.
	Interactive   bool     `json:"interactive,omitempty"`
	TimeoutSec    int      `json:"timeout_sec,omitempty"`
	Env           []string `json:"env,omitempty"`
	SealedSecrets string   `json:"sealed_secrets,omitempty"` // NaCl sealed box to this worker's PubKey
	RepoID        string   `json:"repo_id,omitempty"`
	SnapshotRef   string   `json:"snapshot_ref,omitempty"`
	BaseRef       string   `json:"base_ref,omitempty"`
	BaseBranch    string   `json:"base_branch,omitempty"`
	RemoteGitURL  string   `json:"remote_git_url,omitempty"`
	// Filled in memory after decryption. Never forward a plain --env value.
	openedSecrets map[string]string
	// HoldsSeat: it holds a seat, which is free again once nothing of it
	// is left (gone.go).
	HoldsSeat bool `json:"holds_seat,omitempty"`
	// SeatLocks are the lock folders of its seats here, and SubmittedFrom
	// the machine that is named in them (seatlock.go).
	SeatLocks     []SeatLock `json:"seat_locks,omitempty"`
	SubmittedFrom string     `json:"submitted_from,omitempty"`

	gate *launchGate // the attempt's launch permission (permission.go)
	// With are the repositories the job builds against (takt run --with),
	// checked out beside its own, which then sits at RepoPath under the
	// job's root (gitship.Layout).
	With       []model.WithRepo `json:"with,omitempty"`
	RepoPath   string           `json:"repo_path,omitempty"`
	PrepareCmd string           `json:"prepare_cmd,omitempty"` // runs before the job, in its container or VM
	// What the project's Windows jobs need (takt.yml windows), for a
	// Windows VM: it boots from the project's own image (winproject.go).
	WindowsSetup string           `json:"windows_setup,omitempty"`
	WindowsEnv   []string         `json:"windows_env,omitempty"`
	Project      string           `json:"project,omitempty"`
	Artifacts    []string         `json:"artifacts,omitempty"` // globs a Windows VM job copies back before its VM goes
	Container    *model.Container `json:"container,omitempty"`
	// SentAt is the coordinator's clock when it sent the job: a Linux VM
	// checks its host's clock against it (clocksync.go).
	SentAt time.Time `json:"sent_at,omitempty"`
	// Registry is how a job that can't use this machine's link config
	// reaches the coordinator's registry: one on the coordinator's own
	// machine, or in the Mac's Linux VM. Empty means the worker's link.
	Registry *registry.Access `json:"registry,omitempty"`

	// ForwardPorts are the ports the submitter wants to reach (takt run
	// --forward); Ports is what each became on this machine (assignPorts).
	// AsksToStart: its first process waits for the coordinator's word
	// (permission.go).
	AsksToStart  bool           `json:"asks_to_start,omitempty"`
	ForwardPorts []int          `json:"forward_ports,omitempty"`
	Ports        []forward.Port `json:"ports,omitempty"`

	// objectsDir is the mirror's objects a container checkout borrows (never serialized).
	objectsDir string
	// withObjects are the objects of the --with repositories' mirrors
	// their checkouts borrow (never serialized).
	withObjects []string
	// runAs is the person a --here job runs as on a system install (here_unix.go).
	runAs string
	// session is the --here job's session variables (model.HereSessionEnv)
	// when it runs as runAs: here-shell gets them as an argument, as sudo
	// may reset its environment and systemd-run must not use their bus.
	session []string
}

// ExecResult is the final status of a worker execution.
type ExecResult struct {
	// MissingProgram: the command begins with this program, which isn't on
	// this machine, so nothing of the job ran and nothing of this attempt
	// ever will. ToolHere: the machine's own jobs would find it, so it is
	// this job's search path that lacks it.
	MissingProgram string `json:"missing_program,omitempty"`
	ToolHere       bool   `json:"tool_here,omitempty"`
	// SeatLocked is the lock of a seat that somebody else had, so nothing of
	// the job ran, and nothing of this attempt ever will.
	SeatLocked *SeatLockedOut `json:"seat_locked,omitempty"`
	// NoRoom is the disk that was too full for the job, so nothing of it
	// ran. With LaunchVoid as its InfraError nothing of the attempt ever will.
	NoRoom        *model.VMDisk `json:"no_room,omitempty"`
	ExitCode      int           `json:"exit_code"`
	PeakMemMB     int           `json:"peak_mem_mb"`
	SidecarPeakMB int           `json:"sidecar_peak_mb,omitempty"`
	AvgCPUCores   float64       `json:"avg_cpu_cores,omitempty"`
	PeakCPUCores  float64       `json:"peak_cpu_cores,omitempty"`
	PrepareSec    float64       `json:"prepare_sec,omitempty"`
	CheckoutSec   float64       `json:"checkout_sec,omitempty"` // checking the snapshot out, where that is its own step (a Windows job)
	RunSec        float64       `json:"run_sec,omitempty"`
	InfraError    string        `json:"infra_error,omitempty"`
	FailReason    string        `json:"fail_reason,omitempty"`
	// OOMKills is how many of the job's processes the kernel killed at its
	// memory cap while the job went on (memory.events' oom_kill).
	OOMKills int `json:"oom_kills,omitempty"`
	// RanContainers says a container client (docker, podman) ran among the
	// job's processes: its containers' memory and CPU are the engine's, so
	// PeakMemMB and the cores leave them out.
	RanContainers bool `json:"ran_containers,omitempty"`
	// ContainersCounted says the containers it started ran in a slice of
	// its own (heredocker_linux.go), and their memory and CPU are in its
	// peak and averages.
	ContainersCounted bool `json:"containers_counted,omitempty"`
	// PeakGPUMemMB is the most GPU memory the job's processes held, where
	// the machine measures it (jobsGPUMemHere). The worker fills it in as
	// it answers the result, from its own readings: the runner takes none.
	PeakGPUMemMB int `json:"peak_gpu_mem_mb,omitempty"`
}

// homeDiskGB is the free and total gigabytes of the disk the home
// directory is on.
func homeDiskGB() (free, total int) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, 0
	}
	f, s, _ := paths.DiskSpace(home)
	return int(f >> 30), int(s >> 30)
}

// Probe collects this machine's specs, live numbers, GPUs and features, as
// the machine named name; freshPower detects its power settings again
// instead of reusing a recent reading ("check again").
func Probe(name string, freshPower bool) model.Machine {
	hostShort := ""
	if h, err := os.Hostname(); err == nil {
		hostShort = strings.Split(h, ".")[0]
	}
	if name == "" {
		name = hostShort
	}
	m := model.Machine{
		Name:        name,
		Hostname:    hostShort,
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		Cores:       runtime.NumCPU(),
		Online:      true,
		LastProbeAt: time.Now(),
		Version:     model.BuildVersion,
	}
	m.ProvesGone = true // it answers gone
	m.LocksSeats = true
	m.AsksToStart = true
	m.Tools = toolsHere()
	if accept, err := acceptLabels(); err == nil {
		m.AcceptLabels, m.ChecksLabels = accept, true
	}
	if runtime.GOOS == "darwin" {
		m.FileVault = exec.Command("fdesetup", "isactive").Run() == nil
	}
	_, m.SystemService = paths.SystemInstall()
	m.MemTotalMB, m.MemAvailMB, m.MemPSI = probeMemory()
	m.CommitAvailMB, m.MemUnusedMB = probeCommit(), probeUnused()
	m.MemPressure = memPressureNow()
	m.MemPSI, m.MemPSIJobs, m.SessionsAtCap, m.JobsMemPSI = machineMemPressure(m.MemPSI)
	var containersMB, hereMB int
	m.JobsMemMB, containersMB, hereMB, m.MemMeasured = jobsMemoryHere()
	m.JobsUseMB = containersMB + hereMB
	m.JobsCPUCores = jobsCPUHere()
	if !m.MemMeasured {
		m.JobsMemMB, m.JobsCPUCores, m.NativeMemMeasured = nativeJobsUsage()
	}
	m.InputIdleSec = inputIdleSec()
	m.FreeDiskGB, _ = homeDiskGB()
	m.WorkDisk = workDisk(context.Background())
	m.Storage = measuredStorage.Load()
	gpus := probeHostGPUs()
	m.GPUs = publicGPUs(gpus)
	if len(m.GPUs) > 0 {
		m.JobsGPUMemMB, m.GPUMemMeasured = jobsGPUMemHere()
	}
	m.Telemetry = probeTelemetry(m.MemTotalMB, m.MemAvailMB, m.GPUs)
	m.CPUUsePct = m.Telemetry.CPUUserPct + m.Telemetry.CPUSysPct
	m.CPUPSI, m.CPUPSIMeasured = cpuPressure()
	m.Load1 = m.Telemetry.Load1
	if freshPower {
		recheckSetup()
	}
	sp := loadStaticProbe()
	m.Features = append([]string(nil), sp.Features...)
	m.Docker = sp.Docker
	if !m.MemMeasured && m.Docker != nil {
		// Docker in a VM (a Mac): Docker itself says what each job uses there.
		if byJob, cores, ok := vmJobsMemory(); ok {
			memory, cpu := maps.Clone(byJob), maps.Clone(cores)
			if memory == nil {
				memory = make(map[string]int)
			}
			if cpu == nil {
				cpu = make(map[string]float64)
			}
			maps.Copy(memory, m.JobsMemMB)
			maps.Copy(cpu, m.JobsCPUCores)
			m.JobsMemMB, m.JobsCPUCores, m.VMJobsMeasured = memory, cpu, true
		}
	}
	m.Power = loadPower(freshPower)
	m.Laptop = isLaptop()
	m.JobsBudgetMB = applyJobsBudget(withStoredInteractive(m), containersMB, hereMB)
	m.Headless = nobodyAtItNow()
	if runtime.GOOS != "linux" { // a Mac's Linux VM, a Windows machine's WSL distro
		m.VMDisks = vmDisks()
	}
	m.LastSleep = loadSleepAttempt()
	m.LidClosed = lidSleeps()
	m.WindowsVMHost = probeWindowsVMHost(freshPower)
	m.LinuxVMHost = probeLinuxVMHost(freshPower)
	m.Readiness = append(readiness(m), vmDiskNotes(m.VMDisks)...)
	addUpdateStatus(&m)
	// Offer each GPU capability only where jobs can use it: CUDA on Linux
	// only through Docker's NVIDIA runtime (a card can move to a machine
	// without one), Metal for Mac jobs.
	if len(gpus) > 0 {
		if runtime.GOOS == "darwin" {
			if m.HasFeature("macos-vm") || m.HasFeature("macos-native") || m.HasFeature("mxc") {
				gpus[0].Caps = []string{"metal"}
			}
		} else {
			realGPUHost().assignCaps(gpus, runtime.GOOS != "linux" || (m.Docker != nil && m.Docker.GPU))
		}
		m.GPUs = publicGPUs(gpus)
		m.Features = append(m.Features, gpuFeatures(m.GPUs)...)
	}
	if pub, err := secrets.EnsureWorkerKey(""); err == nil {
		m.PubKey = pub
	}
	return m
}

type redactingWriter struct {
	dst    io.Writer
	values []string
}

func (r *redactingWriter) Write(p []byte) (int, error) {
	if len(r.values) == 0 {
		return r.dst.Write(p)
	}
	redacted := secrets.Redact(string(p), r.values)
	if _, err := r.dst.Write([]byte(redacted)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// RunExec decrypts sealed secrets into memory and runs the job: a shipped
// snapshot in its project's container or a macOS VM, anything else in place.
func RunExec(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if req.JobID != "" {
		req.Env = append(req.Env, "TAKT_JOB_ID="+sanitizeUnit(req.JobID))
	}
	if req.Cores > 0 {
		req.Env = append(req.Env, fmt.Sprintf("TAKT_CORES=%d", req.Cores))
	}
	if req.MemMB > 0 {
		req.Env = append(req.Env, fmt.Sprintf("TAKT_MEM_MB=%d", req.MemMB))
	}
	var secretVals []string
	if req.SealedSecrets != "" {
		envMap, err := secrets.Open("", req.SealedSecrets)
		if err != nil {
			return ExecResult{ExitCode: 1, InfraError: "decrypt secrets: " + err.Error()}
		}
		req.openedSecrets = envMap
		for k, v := range envMap {
			req.Env = append(req.Env, k+"="+v)
			if len(v) >= 4 {
				secretVals = append(secretVals, v)
			}
		}
	}
	if req.Container == nil {
		// A container job adds them itself, after its image's environment.
		req.Env = withCoreEnv(req.Env, req.Cores)
	}
	wrappedOut := out
	if len(secretVals) > 0 && out != nil {
		wrappedOut = &redactingWriter{dst: out, values: secretVals}
	}
	if req.PrepareCmd != "" && wrappedOut != nil {
		watch := &prepareWatch{w: wrappedOut}
		return watch.verdict(runExec(ctx, req, joblog.Notes(watch)))
	}
	return runExec(ctx, req, joblog.Notes(wrappedOut))
}

// runExec is RunExec once the secrets are open: it picks the runner. What a
// runner writes to wrappedOut is Takt's word in the job's log, marked as
// such; only the job's command writes to joblog.Own of it.
func runExec(ctx context.Context, req ExecRequest, wrappedOut io.Writer) ExecResult {
	// Windows' own idle timer never sleeps a machine while it runs a job,
	// whatever kind: native, in a VM, a container in WSL, or --here. A
	// closed lid still wins (keepSystemAwake). Elsewhere it does nothing.
	defer holdAwakeWhile()()
	wrapper, err := jobWrapper()
	if err == nil && wrapper != nil {
		if why := wrapperRefusal(req); why != "" {
			err = errors.New(why)
		}
	}
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	req.wrapper = wrapper
	needs := model.Needs{Features: req.Features}
	if needs.Sandbox() {
		if req.Container != nil || req.SnapshotRef == "" || req.RepoID == "" || !(runtime.GOOS == "linux" && needs.LinuxHost() || runtime.GOOS == "darwin" && req.NativeMac || runtime.GOOS == "windows" && needs.NativeWindows()) {
			return ExecResult{ExitCode: 1, InfraError: "MXC needs a matching native checkout"}
		}
		helper, err := mxcHelper(ctx)
		if err != nil {
			return ExecResult{ExitCode: 1, InfraError: err.Error()}
		}
		req.sandboxHelper = helper
	}
	if req.SnapshotRef != "" && req.RepoID != "" {
		if req.Container != nil {
			return runContainerJob(ctx, req, wrappedOut)
		}
		if needs.LinuxHost() {
			if !needs.Sandbox() && !linuxNativeEnabled() {
				return ExecResult{ExitCode: 1, InfraError: "native Linux jobs are disabled on this worker"}
			}
			return runNativeCheckout(ctx, req, wrappedOut)
		}
		if runtime.GOOS == "darwin" {
			if req.NativeMac {
				return runNativeMacJob(ctx, req, wrappedOut)
			}
			return runMacJob(ctx, req, wrappedOut)
		}
		if runtime.GOOS == "windows" {
			if inWindowsVM(req) && os.Getenv(ephemeralEnv) == "" {
				if !windowsVMsWanted() {
					return ExecResult{ExitCode: 1, InfraError: "Windows VMs are disabled on this worker"}
				}
				return runWindowsJob(ctx, req, wrappedOut) // the host's SSH fallback, as on Linux
			}
			return runNativeWindowsJob(ctx, req, wrappedOut) // natively, or a Windows job's own worker in its VM
		}
		if needs.Windows() && !needs.NativeWindows() {
			return runWindowsJob(ctx, req, wrappedOut) // the host's SSH fallback
		}
		// Takt runs a shipped job only in its project's image or a VM.
		return ExecResult{ExitCode: 1, InfraError: "no image to run this job in: Takt runs jobs in the project's container, a macOS or Windows VM, or --here"}
	}

	// In place: a --here job, or `takt run` while the coordinator is down.
	runStart := time.Now()
	res := Exec(ctx, req, wrappedOut)
	res.RunSec = time.Since(runStart).Seconds()
	return res
}

// macVMShare is where a macOS VM sees the job's checkout (its root).
const macVMShare = "/Volumes/My Shared Files/work"

// runMacJob checks the snapshot out and runs the job in a fresh macOS VM.
func runMacJob(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if why := macOSVMsBlocked(); why != "" {
		return ExecResult{ExitCode: 1, InfraError: why}
	}
	if !macOSVMsOn() {
		return ExecResult{ExitCode: 1, InfraError: "macOS VMs are off on this Mac"}
	}
	if !macVMReady() {
		return ExecResult{ExitCode: 1, InfraError: "macOS VMs aren't ready on this Mac yet"}
	}
	if why := tidyBeforeJob(out); why != "" { // a VM clone needs room
		return req.withoutRoom(why)
	}
	root, workDir, _, err := checkoutJob("", req, req.RemoteGitURL, false, out)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "git checkout: " + err.Error()}
	}
	req.WorkDir = workDir
	if req.WorkSubdir != "" {
		if sub := filepath.Clean(req.WorkSubdir); !filepath.IsAbs(sub) && !strings.HasPrefix(sub, "..") {
			req.WorkDir = filepath.Join(workDir, sub)
		}
	}
	// The VM sees the job's root as its share.
	req.Env = append(req.Env, withEnv(req, macVMShare, slashJoin)...)
	return runInMacVM(ctx, req, root, out)
}

// runContainerJob checks the snapshot out as a repository of its own and
// runs the job in the project's container, then pushes any code it changed.
func runContainerJob(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if runtime.GOOS == "windows" {
		// Windows checks the job out in its WSL distro, on the distro's disk.
		return runContainerInWSL(ctx, req, out)
	}
	if runtime.GOOS == "linux" { // the checkout needs room before the image does
		if why := tidyBeforeJob(out); why != "" {
			return req.withoutRoom(why)
		}
	}
	_, repoRoot, objects, err := checkoutJob("", req, req.RemoteGitURL, true, out)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "git checkout: " + err.Error()}
	}
	req.WorkDir = repoRoot
	if req.WorkSubdir != "" {
		if sub := filepath.Clean(req.WorkSubdir); !filepath.IsAbs(sub) && !strings.HasPrefix(sub, "..") {
			req.WorkDir = filepath.Join(repoRoot, sub)
		}
	}
	req.objectsDir, req.withObjects = objects[0], objects[1:]
	var res ExecResult
	if runtime.GOOS == "darwin" && !linuxVMOn() {
		res = ExecResult{ExitCode: 1, InfraError: "the Linux VM for containers is off on this Mac"}
	} else if runtime.GOOS == "darwin" {
		res = runContainerInLinuxVM(ctx, req, repoRoot, out) // a Mac's Linux jobs run in its VM
	} else {
		res = runInContainer(ctx, req, repoRoot, out)
	}
	return res
}

// FormatMemCap writes a memory cap as --mem takes it: "3G", "4.5G", "512M".
func FormatMemCap(mb int) string { return formatMemCap(mb) }

func formatMemCap(mb int) string {
	if mb >= 1024 && mb%1024 == 0 {
		return fmt.Sprintf("%dG", mb/1024)
	}
	if mb >= 1024 {
		return fmt.Sprintf("%.1fG", float64(mb)/1024.0)
	}
	return fmt.Sprintf("%dM", mb)
}

func sanitizeUnit(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
