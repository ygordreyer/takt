package model

import (
	"fmt"
	"strings"
	"takt.now/takt/internal/program"
	"time"

	"takt.now/takt/internal/power"
)

// Priority is one of four strict classes, highest first.
type Priority int

const (
	PriorityIdle    Priority = 0
	PriorityExplore Priority = 1
	PriorityCheck   Priority = 2
	PriorityShip    Priority = 3
)

func (p Priority) String() string {
	switch p {
	case PriorityShip:
		return "P0"
	case PriorityCheck:
		return "P1"
	case PriorityExplore:
		return "P2"
	case PriorityIdle:
		return "P3"
	default:
		return "unknown"
	}
}

func ParsePriority(s string) (Priority, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "p1", "check":
		return PriorityCheck, nil
	case "p0", "ship":
		return PriorityShip, nil
	case "p2", "explore":
		return PriorityExplore, nil
	case "p3", "idle":
		return PriorityIdle, nil
	default:
		return PriorityCheck, fmt.Errorf("unknown priority %q (use P0, P1, P2, P3 or ship, check, explore, idle)", s)
	}
}

type JobState string

const (
	StateQueued  JobState = "queued"
	StateRunning JobState = "running"
	// StateStarting is only shown (Job.Shown), never stored: running, but
	// its command hasn't started.
	StateStarting  JobState = "starting"
	StateDone      JobState = "done"
	StateFailed    JobState = "failed"
	StateCancelled JobState = "cancelled"
	StateLost      JobState = "lost"
	// StateInterrupted: its run ended without a verdict and its rerun
	// policy (rerun.go) keeps Takt from running it again.
	StateInterrupted JobState = "interrupted"
)

func (s JobState) Terminal() bool {
	return s == StateDone || s == StateFailed || s == StateCancelled || s == StateLost || s == StateInterrupted
}

// Needs declares what a job requires from a machine.
type Needs struct {
	Cores    int      `json:"cores"`
	MemMB    int      `json:"mem_mb"`
	GPUMemMB int      `json:"gpu_mem_mb,omitempty"`
	Features []string `json:"features,omitempty"`
	// Set by sched.EffectiveNeeds only: the part of MemMB the job's compose
	// sidecars get. MemMB less this is the job container's own cap.
	SidecarMemMB int `json:"sidecar_mem_mb,omitempty"`
	// Set by sched.EffectiveNeeds only: what an ordinary run of the job
	// uses, sidecars included, never above MemMB. MemMB is what its worst
	// run may reach.
	TypicalMemMB int `json:"typical_mem_mb,omitempty"`
	// Set by sched.EffectiveNeeds only: the GPU memory the job is expected
	// to take, when it asks for a GPU (GPUMemMB or a GPU capability): what
	// it asked, else what its past runs used. 0: it asks for no GPU.
	GPUForecastMB int `json:"gpu_forecast_mb,omitempty"`
	// GPUForecastGuess says GPUForecastMB is Takt's default: the job named
	// no amount and no run of it, or of a similar job, measured any.
	GPUForecastGuess bool `json:"gpu_forecast_guess,omitempty"`
}

// Container says how a job runs in Docker: which image (a ref, or built from the
// project's own Dockerfile) and which compose sidecars start beside it. Paths are
// relative to the repository root.
type Container struct {
	Source      string            `json:"source"`            // what it was detected from, e.g. "Dockerfile" or ".devcontainer/devcontainer.json"
	Project     string            `json:"project,omitempty"` // names its image and cache volumes, the same in every worktree
	Image       string            `json:"image,omitempty"`
	Dockerfile  string            `json:"dockerfile,omitempty"`
	Context     string            `json:"context,omitempty"`
	Target      string            `json:"target,omitempty"`
	BuildArgs   map[string]string `json:"build_args,omitempty"`
	Compose     []string          `json:"compose,omitempty"` // compose files whose services run as sidecars
	Service     string            `json:"service,omitempty"` // the compose service the job itself is
	RunServices []string          `json:"run_services,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	GPU         bool              `json:"gpu,omitempty"`
	User        string            `json:"user,omitempty"` // the devcontainer's remoteUser or containerUser
	// Memory the compose sidecars may use: their declared limits, a default
	// for each that sets none. SidecarsDeclared means every one set a limit.
	SidecarMemMB     int  `json:"sidecar_mem_mb,omitempty"`
	SidecarsDeclared bool `json:"sidecars_declared,omitempty"`
	// ImageHash is the tag (without its architecture) the client expects
	// the image built from Dockerfile to have (container.ImageHash): the
	// coordinator's registry keeps that tag while the job waits or runs.
	ImageHash string `json:"image_hash,omitempty"`
	// BuildSecrets maps a build secret's id to the takt.yml secret it reads,
	// including aliases for the compose service. Never contains values.
	BuildSecrets map[string]string `json:"build_secrets,omitempty"`
}

// DockerEngine is what a machine's Docker daemon offers. On a Mac it is the
// Linux VM container jobs run in, so its CPUs and memory are smaller than the machine's.
type DockerEngine struct {
	Platform string `json:"platform"` // e.g. linux/arm64
	CPUs     int    `json:"cpus"`
	MemMB    int    `json:"mem_mb"`
	GPU      bool   `json:"gpu,omitempty"`     // nvidia runtime available
	Compose  bool   `json:"compose,omitempty"` // docker compose plugin, for sidecars
	// CgroupDriver is the daemon's cgroup driver (systemd or cgroupfs), and
	// Rootless says it runs as a user: only a rootful daemon with the
	// systemd driver can start containers in takt-containers.slice.
	CgroupDriver string `json:"cgroup_driver,omitempty"`
	Rootless     bool   `json:"rootless,omitempty"`
}

// Machine is a worker host: every machine, the coordinator's own too,
// runs a worker that dialed in on its link.
type Machine struct {
	CommandPower bool   `json:"command_power,omitempty"` // coordinator manages power via local commands
	Name         string `json:"name"`
	Hostname     string `json:"hostname,omitempty"`
	Coordinator  bool   `json:"coordinator,omitempty"` // the coordinator runs here: its worker dialed in over loopback
	Version      string `json:"version,omitempty"`     // the takt build its worker runs
	FileVault    bool   `json:"filevault,omitempty"`   // macOS disk encryption on: after a reboot, nothing runs until someone logs in
	// SystemService: Takt runs here for the whole machine (a LaunchDaemon,
	// a system unit, a Windows service), from boot with no one logged in. A
	// FileVault Mac then needs only its disk unlocked, not a login.
	SystemService bool        `json:"system_service,omitempty"`
	Power         *power.Info `json:"power,omitempty"`        // whether it can sleep and be woken over the network
	AsleepSince   time.Time   `json:"asleep_since,omitempty"` // Takt put it to sleep; a magic packet wakes it
	// LidClosed: its worker said its lid is closed with a lid action that
	// sleeps it (a Windows laptop). It is asleep, Takt never wakes it, and
	// it takes no jobs until the lid opens.
	LidClosed bool `json:"lid_closed,omitempty"`
	// DrainingSince is when someone drained it: it takes no new job while
	// the ones running there finish, and with RemoveWhenDrained Takt
	// removes it from the fleet once they have.
	DrainingSince     time.Time `json:"draining_since,omitempty"`
	RemoveWhenDrained bool      `json:"remove_when_drained,omitempty"`
	// WakeFailures counts the wakes in a row it didn't come back from. At
	// MaxWakeTries Takt stops sending it wake packets (see WontWake) until
	// it connects again by itself.
	WakeFailures int         `json:"wake_failures,omitempty"`
	Upgrade      string      `json:"upgrade,omitempty"`       // current worker upgrade, including measured download progress
	Readiness    []ReadyItem `json:"readiness,omitempty"`     // what it still needs before it takes some or all jobs
	EphemeralJob string      `json:"ephemeral_job,omitempty"` // a Windows job's VM: it runs that job only, and goes with it
	State        string      `json:"state,omitempty"`         // filled in for status: see MachineState
	AutoSleep    bool        `json:"auto_sleep,omitempty"`    // sleep it when idle, wake it when work needs it
	Interactive  *bool       `json:"interactive,omitempty"`   // someone uses it: keep it responsive (nil: never set, see InteractiveMode)
	// AutoSleepAfterSec is how long it stays idle before auto-sleep puts
	// it to sleep (0: DefaultAutoSleepAfter, see SleepsAfter).
	// InteractiveKeepCores and InteractiveKeepMemMB are what Interactive
	// mode keeps for the person at it (0: Takt's own share, see
	// sched.KeepCores and sched.KeepMemMB).
	AutoSleepAfterSec    int `json:"auto_sleep_after_sec,omitempty"`
	InteractiveKeepCores int `json:"interactive_keep_cores,omitempty"`
	InteractiveKeepMemMB int `json:"interactive_keep_mem_mb,omitempty"`
	// SubmitOff: commands on this machine (its CLI and its agents, with its
	// token) may not send jobs to other machines, cancel others' jobs, or
	// sleep and wake other machines. Jobs stay on this machine automatically.
	// Commands still read the fleet's status and wait on their own jobs. Off by
	// default (see MaySubmit), and set only on the coordinator's machine.
	SubmitOff bool `json:"submit_off,omitempty"`
	// AcceptLabels: it takes only jobs whose every label is among these
	// (labels.go); empty takes every job. AcceptLabelsSet says someone
	// decided, even for every job; ChecksLabels that its worker refuses
	// the others itself.
	AcceptLabels    []string `json:"accept_labels,omitempty"`
	AcceptLabelsSet bool     `json:"accept_labels_set,omitempty"`
	ChecksLabels    bool     `json:"checks_labels,omitempty"`
	// AsksToStart: a job's command there waits for the coordinator's word.
	// Tools says of each program asked about whether a job there finds it.
	AsksToStart bool            `json:"asks_to_start,omitempty"`
	Tools       map[string]bool `json:"tools,omitempty"`
	// SeatLocks are the lock folders of seats there, as seat=folder
	// (seatlock.go). LocksSeats: its worker takes them. SeatLocked says of
	// those that can't be taken now why, as last probed.
	SeatLocks  []string                 `json:"seat_locks,omitempty"`
	LocksSeats bool                     `json:"locks_seats,omitempty"`
	SeatLocked map[string]SeatLockState `json:"seat_locked,omitempty"`
	// ProvesGone: its worker can prove that nothing of a job is left, which
	// a seat needs (seats.go).
	ProvesGone   bool           `json:"proves_gone,omitempty"`
	Laptop       bool           `json:"laptop,omitempty"`   // it has a battery: Interactive mode is on unless someone turned it off
	Headless     bool           `json:"headless,omitempty"` // nobody sits at it (a cloud VM, a server with no display and nobody logged in at it): no desktop advice
	VMDisks      []VMDisk       `json:"vm_disks,omitempty"` // the disks of the VMs Takt runs jobs in here, as last read
	Storage      *WorkerStorage `json:"storage,omitempty"`
	WorkDisk     *VMDisk        `json:"work_disk,omitempty"`      // the disk jobs write to here (its cache dir's or Docker's, whichever has less free), as last probed
	WindowsVMs   *bool          `json:"windows_vms,omitempty"`    // it runs Windows jobs in VMs (nil: never set, off)
	VMsByDefault bool           `json:"vms_by_default,omitempty"` // legacy Windows setup with automatic guests
	// WindowsVMHost is what a Windows machine lacks to run Windows VMs
	// itself (QEMU on the Windows Hypervisor Platform): nil from a worker
	// too old to say, or a machine that isn't Windows.
	WindowsVMHost *HostCheck `json:"windows_vm_host,omitempty"`
	MacNative     bool       `json:"macos_native,omitempty"` // explicitly selected native mode
	MacOSVMs      *bool      `json:"macos_vms,omitempty"`    // nil uses the worker default, false disables macOS jobs
	LinuxVM       *bool      `json:"linux_vm,omitempty"`     // a Mac or Windows machine runs container jobs in its Linux VM (nil: never set)
	// LinuxVMHost is what a Windows machine lacks to run its Linux VM (a
	// WSL 2 distro): nil from a worker too old to say, or a machine that
	// isn't Windows.
	LinuxVMHost *HostCheck `json:"linux_vm_host,omitempty"`
	PausedSince time.Time  `json:"paused_since,omitempty"` // someone stopped using it ("paused" before): it runs nothing and Takt never wakes it; with auto-sleep on, Takt sleeps it once nobody has used it for a while (InputIdleSec)
	// InputIdleSec is how long nobody has used the machine (no key or
	// pointer event, no remote login): nil where its worker can't tell.
	InputIdleSec *int      `json:"input_idle_sec,omitempty"`
	ShutDownAt   time.Time `json:"shut_down_at,omitempty"` // its worker said the system was shutting down
	OS           string    `json:"os"`
	Arch         string    `json:"arch"`
	Cores        int       `json:"cores"`
	CPUUsePct    float64   `json:"cpu_use_pct"`
	// CPUPSI is Linux's CPU pressure (PSI some avg10): how much of the
	// last ten seconds work waited for a CPU. CPUPSIMeasured says the
	// machine reports it.
	CPUPSI         float64 `json:"cpu_psi,omitempty"`
	CPUPSIMeasured bool    `json:"cpu_psi_measured,omitempty"`
	Load1          float64 `json:"load_1"`
	MemTotalMB     int     `json:"mem_total_mb"`
	MemAvailMB     int     `json:"mem_avail_mb"`
	// CommitAvailMB is what Windows can still commit (memory and page
	// file), which may run out before its memory does. 0: not said.
	CommitAvailMB int `json:"commit_avail_mb,omitempty"`
	// MemUnusedMB is, on macOS, what it gives a program at once, with
	// nothing compressed or swapped: free, purgeable and file-backed pages.
	// MemAvailMB there counts what programs hold as available too, since
	// macOS could compress it, so it doesn't fall as jobs grow. 0: not said.
	MemUnusedMB int `json:"mem_unused_mb,omitempty"`
	// MemPressure is set while the system itself says memory is short
	// ("warn" or "critical" on macOS, "critical" on Windows): it swaps, or
	// is about to.
	MemPressure string `json:"mem_pressure,omitempty"`
	// SafetyMemMB is the least memory jobs promised theirs leave free
	// here, whatever the person's programs use already: the store fills it
	// in from the fleet's settings under the held policy, else it is 0.
	SafetyMemMB int `json:"safety_mem_mb,omitempty"`
	// CPUCheck is how fast a tiny process gets through here at the priority
	// jobs run at (macOS, Windows). nil: its worker doesn't time one.
	CPUCheck *CPUCheck `json:"cpu_check,omitempty"`
	// MemPSI is Linux's memory pressure (PSI some avg10) outside Takt's
	// jobs: what admission goes by. A job stalled at its own cap counts
	// toward the host's figure too, but leaves the machine's memory free
	// for others; MemPSIJobs is the jobs' own (the most any job cgroup reads).
	MemPSI     float64 `json:"mem_psi"`
	MemPSIJobs float64 `json:"mem_psi_jobs,omitempty"`
	// SessionsAtCap are the coding agent sessions here stalled at their own
	// memory cap (Linux, in takt-agents.slice). Their stall is left out of
	// MemPSI like a job's: it slows that session, not the machine.
	SessionsAtCap []SessionPressure `json:"sessions_at_cap,omitempty"`
	// JobsMemPSI is each running job's own memory pressure (PSI some
	// avg10), by job id, where it is 1% or more: a job waiting for memory,
	// said on its own row rather than as the machine's.
	JobsMemPSI map[string]float64 `json:"jobs_mem_psi,omitempty"`
	// MemMeasured says its worker measures what its jobs use (Linux, cgroup
	// v2): jobs then start by measured room, not by what each reserved.
	// JobsMemMB is each running job's memory by id (its working set: what
	// it holds less the file cache the kernel can drop), JobsUseMB all the
	// jobs' together, and JobsBudgetMB the ceiling its worker last put on
	// the jobs together (0: none).
	MemMeasured bool           `json:"mem_measured,omitempty"`
	JobsMemMB   map[string]int `json:"jobs_mem_mb,omitempty"`
	// NativeMemMeasured means the worker can sample its host jobs without
	// a shared memory ceiling (macOS process trees, Windows Job Objects).
	NativeMemMeasured bool `json:"native_mem_measured,omitempty"`
	// GPUMemMeasured says its worker measures the GPU memory each process
	// holds on its NVIDIA cards (nvidia-smi): jobs then start by what a
	// card really has free, not by what each reserved. JobsGPUMemMB is each
	// running job's GPU memory by id, as its processes hold it now.
	GPUMemMeasured bool           `json:"gpu_mem_measured,omitempty"`
	JobsGPUMemMB   map[string]int `json:"jobs_gpu_mem_mb,omitempty"`
	// JobsCPUCores is each running job's CPU use by id, in cores, over the
	// last few seconds. A job that isn't in it isn't measured.
	JobsCPUCores map[string]float64 `json:"jobs_cpu_cores,omitempty"`
	JobsUseMB    int                `json:"jobs_use_mb,omitempty"`
	JobsBudgetMB int                `json:"jobs_budget_mb,omitempty"`
	GPUs         []GPU              `json:"gpus,omitempty"`
	FreeDiskGB   int                `json:"free_disk_gb"`
	Features     []string           `json:"features,omitempty"`
	Telemetry    *MachineTelemetry  `json:"telemetry,omitempty"`
	History      []TelemetryPoint   `json:"history,omitempty"`
	PubKey       string             `json:"pub_key,omitempty"` // Base64 NaCl X25519 public key for sealed Takt secrets
	Online       bool               `json:"online"`
	OfflineSince time.Time          `json:"offline_since,omitempty"`
	LastProbeAt  time.Time          `json:"last_probe_at"`
	Docker       *DockerEngine      `json:"docker,omitempty"` // Reachable Docker daemon, if any
	// VMJobsMeasured says JobsMemMB holds what each container job uses in
	// the machine's Docker VM (a Mac), as Docker reports it.
	VMJobsMeasured bool `json:"vm_jobs_measured,omitempty"`

	// InteractiveApplied is the Interactive mode its worker last applied to the jobs
	// running there (nil: not yet, or a worker too old to apply it live).
	InteractiveApplied *bool `json:"interactive_applied,omitempty"`

	// LastSleep is what its worker saw the last time it asked the OS to
	// sleep (nil: never, or a worker too old to say).
	LastSleep *SleepAttempt `json:"last_sleep,omitempty"`
}

// CPUCheck is the last tiny process a worker timed at the priority its
// jobs get (worker/cpucheck.go).
type CPUCheck struct {
	TookMS  int       `json:"took_ms"`           // how long it took, or has taken so far
	Waiting bool      `json:"waiting,omitempty"` // it isn't through yet
	Slow    bool      `json:"slow,omitempty"`    // it took so long that jobs would starve here, and hasn't been quick again since
	Since   time.Time `json:"since,omitzero"`    // when it got slow
	// SharePct is how much of a processor a busy program gets at that
	// priority, as last measured (nil: not yet, or a worker too old to say).
	// Overloaded says it has been little for a while, and not because of
	// Takt's own jobs. Old says the worker, itself short of processor time,
	// measured nothing lately.
	SharePct   *int `json:"share_pct,omitempty"`
	Overloaded bool `json:"overloaded,omitempty"`
	Old        bool `json:"old,omitempty"`
}

// CPUStarved says why m gets no new jobs for want of processor time, or "":
// not even a tiny process gets through now.
func (m Machine) CPUStarved() string {
	c := m.CPUCheck
	if c == nil || !c.Slow || !c.Waiting {
		return ""
	}
	d, step := time.Duration(c.TookMS)*time.Millisecond, 100*time.Millisecond
	if d >= 10*time.Second {
		step = time.Second
	}
	return "starved: a tiny process at its jobs' priority has waited " + d.Round(step).String() + " for processor time"
}

// CPUOverloaded says how other work slows the jobs on m down, or "", and
// how much of a processor one would get, in percent.
func (m Machine) CPUOverloaded() (why string, share int) {
	c := m.CPUCheck
	switch {
	case c == nil:
		return "", 100
	case c.Overloaded && c.SharePct != nil:
		return fmt.Sprintf("a job would get about %d%% of a processor", *c.SharePct), *c.SharePct
	case c.Slow && !c.Waiting:
		return "a tiny process took " + time.Duration(c.TookMS*int(time.Millisecond)).Round(100*time.Millisecond).String() + " to run", 0
	case c.Old:
		return "its worker gets too little processor time to say how much", 0
	case c.SharePct != nil:
		return "", *c.SharePct
	}
	return "", 100
}

// DefaultSafetyMemMB is Machine.SafetyMemMB of a machine with totalMB
// where the fleet sets none.
func DefaultSafetyMemMB(totalMB int) int {
	return min(4*1024, totalMB/4)
}

// SessionPressure is an agent session stalled at its own memory cap.
type SessionPressure struct {
	Agent   string  `json:"agent"`             // the agent its scope is named after: claude, codex
	Project string  `json:"project,omitempty"` // the folder it works in, by name, when the worker can read it
	MemMB   int     `json:"mem_mb"`            // what it uses
	CapMB   int     `json:"cap_mb"`            // its MemoryHigh, else MemoryMax
	PSIFull float64 `json:"psi_full"`          // memory PSI full avg10: all of it waited
	Scope   string  `json:"scope,omitempty"`   // its systemd scope: takt-agent-claude-1234.scope
	// Procs are its biggest processes by memory, the agent itself left
	// out: what to move to takt run.
	Procs []SessionProc `json:"procs,omitempty"`
}

// SessionProc is one process of a session: its program and first
// argument only, since a full command line can carry a secret.
type SessionProc struct {
	PID     int    `json:"pid"`
	MemMB   int    `json:"mem_mb"`
	Command string `json:"command"`
}

// SleepAttempt is a worker's last call to put its machine to sleep.
type SleepAttempt struct {
	At time.Time `json:"at"` // when it asked the OS
	// Err is why the OS refused; empty when it accepted.
	Err string `json:"err,omitempty"`
	// BackAfterSec is how long the call took to return: the OS returns from
	// a sleep when the machine wakes, so a few seconds means it never slept
	// or woke at once. 0 while the call hasn't returned.
	BackAfterSec float64 `json:"back_after_sec,omitempty"`
}

// Describe says what the attempt shows, for a machine Takt thought asleep
// that still answers.
func (s *SleepAttempt) Describe() string {
	switch {
	case s == nil:
		return "its worker still answers and reported no attempt to sleep"
	case s.Err != "":
		return "the OS refused: " + s.Err
	case s.BackAfterSec > 0:
		return fmt.Sprintf("the sleep call returned after %.0fs and it kept running", s.BackAfterSec)
	default:
		return "its worker still answers on the network"
	}
}

// TelemetryPoint is one compact time-series sample kept in a short coordinator ring buffer.
type TelemetryPoint struct {
	TS           int64   `json:"ts"`
	CPUUser      float64 `json:"cpu_user"`
	CPUSys       float64 `json:"cpu_sys"`
	MemUsedPct   float64 `json:"mem_pct"`
	MemPSI       float64 `json:"mem_psi"`
	GPUUtil      float64 `json:"gpu_util,omitempty"`
	GPUVramPct   float64 `json:"gpu_vram,omitempty"`
	DiskReadBPS  int64   `json:"disk_r,omitempty"`
	DiskWriteBPS int64   `json:"disk_w,omitempty"`
	NetRxBPS     int64   `json:"net_rx,omitempty"`
	NetTxBPS     int64   `json:"net_tx,omitempty"`
}

// SensorReading is a temperature, fan, or power sensor reading.
type SensorReading struct {
	Name  string  `json:"name"`
	Kind  string  `json:"kind"` // temp | fan | power
	Value float64 `json:"value"`
	Unit  string  `json:"unit"` // °C | rpm | W | %
}

// ProcStat is a grouped process entry (name + process count, OmaStats style).
type ProcStat struct {
	Name   string  `json:"name"`
	Count  int     `json:"count"`
	CPUPct float64 `json:"cpu_pct"`
	MemMB  int     `json:"mem_mb"`
}

// MachineTelemetry holds the latest OmaStats-style snapshot from a worker.
type MachineTelemetry struct {
	CPUUserPct   float64         `json:"cpu_user_pct"`
	CPUSysPct    float64         `json:"cpu_sys_pct"`
	PerCorePct   []float64       `json:"per_core_pct,omitempty"`
	Load1        float64         `json:"load1"`
	Load5        float64         `json:"load5"`
	Load15       float64         `json:"load15"`
	UptimeSec    int64           `json:"uptime_sec"`
	MemAppsMB    int             `json:"mem_apps_mb"`
	MemCachedMB  int             `json:"mem_cached_mb"`
	MemFreeMB    int             `json:"mem_free_mb"`
	SwapTotalMB  int             `json:"swap_total_mb"`
	SwapUsedMB   int             `json:"swap_used_mb"`
	MemPSIFull   float64         `json:"mem_psi_full"`
	DiskTotalGB  int             `json:"disk_total_gb"`
	DiskReadBPS  int64           `json:"disk_read_bps"`
	DiskWriteBPS int64           `json:"disk_write_bps"`
	NetRxBPS     int64           `json:"net_rx_bps"`
	NetTxBPS     int64           `json:"net_tx_bps"`
	Sensors      []SensorReading `json:"sensors,omitempty"`
	TopCPU       []ProcStat      `json:"top_cpu,omitempty"`

	// DiskIOKnown and NetKnown say the rates above were measured (over the
	// time since the previous probe), so 0 means quiet, not unknown.
	DiskIOKnown bool `json:"disk_io_known,omitempty"`
	NetKnown    bool `json:"net_known,omitempty"`
	// MemPressure is the OS's own memory pressure where there is no PSI:
	// normal, warn or critical (macOS's pressure level; on Windows the
	// commit charge against the commit limit). MemPressureNote says what it
	// was read from. Linux reports PSI (MemPSIFull, Machine.MemPSI) instead.
	MemPressure     string `json:"mem_pressure,omitempty"`
	MemPressureNote string `json:"mem_pressure_note,omitempty"`
}

// GPU is one graphics card a machine has. Caps are the GPU capabilities
// jobs on this machine can really use through it (see GPUCapabilities):
// empty when the card is here but nothing can reach it yet.
type GPU struct {
	Vendor    string   `json:"vendor"`           // nvidia, amd, intel, apple
	Model     string   `json:"model"`            // e.g. "AMD Radeon RX 570"
	Driver    string   `json:"driver,omitempty"` // the kernel driver: nvidia, amdgpu, i915, xe
	Target    string   `json:"target,omitempty"` // AMD's shader ISA, e.g. gfx803: says whether ROCm can use it
	Shared    bool     `json:"shared,omitempty"` // integrated: it uses system memory, MemMB is 0
	Caps      []string `json:"caps,omitempty"`
	MemMB     int      `json:"mem_mb"`
	MemUsedMB int      `json:"mem_used_mb,omitempty"`
	UtilPct   int      `json:"util_pct,omitempty"`
	TempC     int      `json:"temp_c,omitempty"`
	PowerW    int      `json:"power_w,omitempty"`
	FanPct    int      `json:"fan_pct,omitempty"`

	// UtilKnown says UtilPct was measured, so 0 means idle; without it the
	// card's load is unknown and the dashboard shows none.
	UtilKnown bool `json:"util_known,omitempty"`
}

// GPUCapabilities are what a job asks for to use a GPU, named by what it
// does, never by vendor. A machine advertises one only when its jobs can
// really use it.
var GPUCapabilities = []string{"cuda", "nvenc", "vaapi", "vulkan", "opengl", "rocm", "metal"}

// IsGPUCapability says whether f is one of GPUCapabilities.
func IsGPUCapability(f string) bool {
	for _, c := range GPUCapabilities {
		if c == f {
			return true
		}
	}
	return false
}

// GPUAliasNote is what Takt says once to a job that asks for the old plain gpu.
const GPUAliasNote = "takt: --feature gpu means cuda; ask for the capability you need (cuda, nvenc, vaapi, vulkan, opengl, rocm, metal)"

// GPUCapability maps the old plain "gpu" to the capability it always meant,
// cuda (an NVIDIA card through Docker's NVIDIA runtime); anything else is
// itself.
func GPUCapability(f string) string {
	if f == "gpu" {
		return "cuda"
	}
	return f
}

// CanonicalFeatures maps the gpu alias in a job's features to cuda, without
// repeating one it already has. aliased says whether it did, so the caller
// can tell the person once.
func CanonicalFeatures(features []string) (out []string, aliased bool) {
	seen := map[string]bool{}
	for _, f := range features {
		if f == "gpu" {
			aliased = true
		}
		f = GPUCapability(f)
		if seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out, aliased
}

// HasAnyCap says whether g offers one of caps. A card reported by a worker
// from before capabilities were named carries none: an NVIDIA card meant
// cuda and nvenc then.
func (g GPU) HasAnyCap(caps ...string) bool {
	have := g.Caps
	if len(have) == 0 && g.Vendor == "nvidia" && g.Driver == "" {
		have = []string{"cuda", "nvenc"}
	}
	for _, c := range caps {
		for _, h := range have {
			if h == c {
				return true
			}
		}
	}
	return false
}

// HasFeature reports a probed feature; "on:<name>" pins a job to one machine.
// The old plain "gpu" means cuda.
func (m Machine) HasFeature(f string) bool {
	f = GPUCapability(f)
	if name, ok := strings.CutPrefix(f, "on:"); ok {
		return name == m.Name || (name == m.Hostname && m.Hostname != "")
	}
	if name, ok := program.ToolName(f); ok {
		return m.Tools[name]
	}
	for _, have := range m.Features {
		if GPUCapability(have) == f { // a worker from before advertised gpu too
			return true
		}
	}
	return false
}

// ReadyItem is something a machine still needs before it takes some jobs:
// an image downloading, Docker not running. A blocking item keeps it from
// the jobs it serves; others (the Xcode image while the base image is in)
// only hold the jobs that need them.
type ReadyItem struct {
	What     string `json:"what"`
	Detail   string `json:"detail"`
	Fix      string `json:"fix,omitempty"`     // a command someone runs once; set when it needs setup
	Percent  int    `json:"percent,omitempty"` // download progress, 0-100
	Blocking bool   `json:"blocking,omitempty"`
	Info     bool   `json:"info,omitempty"` // nothing waits for it: the machine takes every job, and the note says what works less well until someone runs Fix
}

// SetupFailed starts the Detail of a blocking readiness item whose setup
// failed and which Takt tries again by itself (a Windows machine's Linux
// VM): there is no command to run, but it is a problem, not progress.
const SetupFailed = "couldn't set itself up: "

// GitReadyWhat names the readiness item of a Linux or macOS machine without
// git. (A Windows machine says it by not advertising the "git" feature.)
const GitReadyWhat = "git"

// VMsUnsupportedWhat names the readiness note of a Mac that can't start
// VMs at all (a macOS VM without nested virtualization): it runs only
// --here jobs.
const VMsUnsupportedWhat = "VMs"

// NoGit says whether m's worker said it has no git, so it can't receive
// the code of a job shipped to it. A worker too old to say counts as
// having it.
func (m Machine) NoGit() bool {
	for _, r := range m.Readiness {
		if r.What == GitReadyWhat && r.Blocking {
			return true
		}
	}
	return false
}

// VMDisk is the disk of a VM Takt owns and runs jobs in on a machine (a
// Mac's Linux VM, a Windows machine's WSL 2 distro): its Docker's free
// space and size, as last read (the VM may be stopped since).
type VMDisk struct {
	Name      string    `json:"name"` // "Linux VM"
	FreeBytes uint64    `json:"free_bytes"`
	SizeBytes uint64    `json:"size_bytes"`
	At        time.Time `json:"at"`
	// GrowToGB is set while Takt has the VM stopped to grow its disk from
	// GrowFromGB (in GB, as the VM's disk is set): jobs for the VM wait.
	GrowFromGB int `json:"grow_from_gb,omitempty"`
	GrowToGB   int `json:"grow_to_gb,omitempty"`
}

// VMDiskGrowing says whether m has its Linux VM stopped to grow its disk.
func (m Machine) VMDiskGrowing() bool {
	for _, d := range m.VMDisks {
		if d.GrowToGB > 0 {
			return true
		}
	}
	return false
}

// DiskFull says whether m's disk that jobs write to has less than pct
// percent free.
func (m Machine) DiskFull(pct int) bool {
	return m.WorkDisk != nil && m.WorkDisk.SizeBytes > 0 && m.WorkDisk.FreePercent() < pct
}

// FreePercent is how much of the disk is free, rounded down.
func (d VMDisk) FreePercent() int {
	if d.SizeBytes == 0 {
		return 100
	}
	return int(d.FreeBytes * 100 / d.SizeBytes)
}

// Machine states, as takt status and the dashboard show them.
const (
	StateReady          = "ready"
	StateGettingReady   = "getting ready"
	StateNeedsSetup     = "needs setup"
	StateAsleep         = "asleep"
	StateMachineStopped = "jobs off"
	StateDraining       = "draining"
	StateOff            = "off"
	StateOffline        = "offline"
)

// MachineState is what m is doing: ready for jobs, getting ready (a
// download), needing setup (someone runs a fix), asleep, waiting for a
// login (FileVault), off (its system shut down), offline, stopped
// (someone stopped using it) or draining (someone drained it).
func (m Machine) MachineState() string {
	switch {
	case m.Asleep():
		return StateAsleep
	case m.Off() || m.WaitingForLogin(): // Takt can't tell a FileVault Mac at its login from one turned off
		return StateOff
	case !m.Online:
		return StateOffline
	case m.Paused():
		return StateMachineStopped
	case m.Draining():
		return StateDraining
	}
	setup, getting := false, false
	for _, r := range m.Readiness {
		if !r.Blocking {
			continue
		}
		if r.Fix != "" {
			setup = true
		} else {
			getting = true
		}
	}
	switch {
	case setup:
		return StateNeedsSetup
	case getting:
		return StateGettingReady
	}
	return StateReady
}

// MaxWakeTries is how many wakes in a row a machine may miss before Takt
// stops trying: a Windows laptop in Modern Standby ignores the magic packet
// on its USB network adapter, and every try kept its jobs "waking" it.
const MaxWakeTries = 3

// WontWake says whether m missed MaxWakeTries wakes in a row: Takt sends it
// no more wake packets until it connects again by itself.
func (m Machine) WontWake() bool { return m.WakeFailures >= MaxWakeTries }

// WontWakeWhy says so in words, for logs and wait reasons.
func (m Machine) WontWakeWhy() string {
	if m.CommandPower {
		return fmt.Sprintf("did not reconnect after %d wake attempts", m.WakeFailures)
	}
	return fmt.Sprintf("can't be woken by Wake-on-LAN (it didn't come back after %d tries)", m.WakeFailures)
}

// Asleep says whether Takt put m to sleep and it hasn't woken since.
func (m Machine) Asleep() bool {
	return !m.AsleepSince.IsZero()
}

// Paused says whether someone stopped using m: Takt runs nothing there
// (the jobs it ran went back to the queue) and neither sleeps nor wakes it.
func (m Machine) Paused() bool {
	return !m.PausedSince.IsZero()
}

// Draining says whether someone drained m: it takes no new job, and the
// ones running there finish.
func (m Machine) Draining() bool {
	return !m.DrainingSince.IsZero()
}

// WaitingForLogin says whether m is a FileVault Mac that shut down and
// hasn't come back: turned off, or restarted and stopped at FileVault's
// login, which has no network, so Takt can't tell the two apart. It runs
// nothing until someone turns it on or logs in.
func (m Machine) WaitingForLogin() bool {
	return !m.Online && m.FileVault && !m.ShutDownAt.IsZero()
}

// Off says whether m's worker said its system was shutting down and it
// hasn't come back: someone turned it off (a FileVault Mac waits for a
// login instead). It isn't asleep: Wake-on-LAN turns it on only if its
// firmware allows waking from off.
func (m Machine) Off() bool {
	return !m.Online && !m.ShutDownAt.IsZero() && !m.WaitingForLogin()
}

// InteractiveMode says whether someone uses m, so Takt keeps it responsive:
// it leaves cores and memory unbooked for them and runs jobs there at the
// lowest CPU and IO priority. Never set, it is on for laptops.
func (m Machine) InteractiveMode() bool {
	if m.Interactive != nil {
		return *m.Interactive
	}
	return m.Laptop
}

// MaySubmit says whether commands on m may send jobs to other machines:
// yes, unless someone on the coordinator's machine turned that off.
func (m Machine) MaySubmit() bool { return !m.SubmitOff }

// An auto-sleep machine sleeps after DefaultAutoSleepAfter idle, unless
// someone set another time for it, from MinAutoSleepAfter to
// MaxAutoSleepAfter.
const (
	DefaultAutoSleepAfter = 10 * time.Minute
	MinAutoSleepAfter     = time.Minute
	MaxAutoSleepAfter     = 24 * time.Hour
)

// SleepsAfter is how long m stays idle before auto-sleep puts it to sleep.
func (m Machine) SleepsAfter() time.Duration {
	if m.AutoSleepAfterSec > 0 {
		return time.Duration(m.AutoSleepAfterSec) * time.Second
	}
	return DefaultAutoSleepAfter
}

// IdleWords says an idle time as people do: "10 minutes", "1 hour", "90
// minutes".
func IdleWords(d time.Duration) string {
	unit := func(n time.Duration, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return unit(d/time.Hour, "hour")
	case d >= time.Minute && d%time.Minute == 0:
		return unit(d/time.Minute, "minute")
	}
	return d.String()
}

// WindowsVMsOn says whether someone turned Windows VMs on for m: only then
// does it get the Windows image and run Windows jobs. Off unless turned on.
func (m Machine) WindowsVMsOn() bool { return m.WindowsVMs != nil && *m.WindowsVMs }

// MacOSVMsOn says whether a Mac runs macOS jobs in VMs. Legacy workers default to VMs.
func (m Machine) MacOSVMsOn() bool {
	if m.MacOSVMs != nil {
		return *m.MacOSVMs
	}
	return !m.MacNative && !m.HasFeature("macos-native")
}

// LinuxVMOn retains existing guest settings. New Macs and PCs start without a Linux guest.
func (m Machine) LinuxVMOn() bool {
	if m.LinuxVM == nil {
		switch m.OS {
		case "darwin":
			return m.HasFeature("linux-vm") // preserve an existing guest
		case "windows":
			return m.VMsByDefault
		default:
			return m.OS == "linux"
		}
	}
	return *m.LinuxVM
}

// HostCheck is what a machine lacks for some kind of work, and what fixes it.
type HostCheck struct {
	Missing string `json:"missing,omitempty"` // "" when it has everything
	Fix     string `json:"fix,omitempty"`     // what someone does once on it
}

// Capability is one kind of work a machine can run besides containers, for
// its settings: whether it is on, and why not when the machine can't have it.
type Capability struct {
	Key    string `json:"key"`               // windows_vms, macos_vms or linux_vm
	Label  string `json:"label"`             // what the dashboard calls it
	On     bool   `json:"on"`                // turned on (always off when the machine can't have it)
	WhyNot string `json:"why_not,omitempty"` // set when the machine can't have it
	// Fix is set with WhyNot when the machine can't have it yet: what
	// someone does once on it (an administrator's command, a restart).
	Fix string `json:"fix,omitempty"`
}

// Capabilities lists what m can run besides containers and what is on.
func (m Machine) Capabilities() []Capability {
	if m.EphemeralJob != "" {
		return nil // a Windows job's own VM
	}
	caps := []Capability{
		{Key: "windows_vms", Label: "Windows VMs", WhyNot: m.WindowsVMsWhyNot(), Fix: m.windowsVMsFix()},
		{Key: "macos_vms", Label: "macOS VMs", WhyNot: m.macWhyNot()},
		{Key: "linux_vm", Label: "Linux VM for containers", WhyNot: m.linuxVMWhyNot(), Fix: m.linuxVMFix()},
	}
	for i := range caps {
		caps[i].On = caps[i].WhyNot == "" && m.CapabilityOn(caps[i].Key)
	}
	return caps
}

// WindowsImageMinFreeGB is the free disk a machine needs to get its
// Windows image: the ISO (8 GB), the drivers, and the installed image
// (about 25 GB) with room to spare.
const WindowsImageMinFreeGB = 60

// FreeGBForImages is the free disk, in GB, where m keeps its VM images (its
// cache's disk, as last probed), or -1 when it never said.
func (m Machine) FreeGBForImages() int {
	if m.WorkDisk != nil && m.WorkDisk.SizeBytes > 0 {
		return int(m.WorkDisk.FreeBytes >> 30)
	}
	if m.FreeDiskGB > 0 {
		return m.FreeDiskGB
	}
	return -1
}

// WindowsVMsWhyNot says why m can't run Windows VMs, or "" when it can:
// they need an x86_64 machine with Linux and KVM, or Windows with QEMU on
// the Windows Hypervisor Platform, where what its worker says is missing
// can be fixed (windowsVMsFix).
func (m Machine) WindowsVMsWhyNot() string {
	switch {
	case m.OS == "windows" && m.Arch != "amd64":
		return "needs an x86_64 machine"
	case m.OS == "windows" && m.WindowsVMHost == nil:
		return "its worker is too old to run Windows VMs on Windows (update it)"
	case m.OS == "windows":
		return m.WindowsVMHost.Missing
	case m.OS != "linux":
		return "needs a Linux machine with KVM, or Windows"
	case m.Arch != "amd64":
		return "needs an x86_64 machine"
	case !m.HasFeature("kvm"):
		return "needs KVM (/dev/kvm)"
	}
	return ""
}

// windowsVMsFix is what someone does once on m so it can run Windows VMs,
// when it can't yet.
func (m Machine) windowsVMsFix() string {
	if m.OS == "windows" && m.WindowsVMHost != nil && m.WindowsVMHost.Missing != "" {
		return m.WindowsVMHost.Fix
	}
	return ""
}

// linuxVMWhyNot says why m can't run container jobs in a Linux VM, or ""
// when it can: a Mac with Apple silicon (a Tart VM), or a Windows machine
// with WSL 2, where what its worker says is missing can be fixed
// (linuxVMFix). A Linux machine runs containers itself.
func (m Machine) linuxVMWhyNot() string {
	switch {
	case m.OS == "windows" && m.LinuxVMHost == nil:
		return "its worker is too old to run a Linux VM on Windows (update it)"
	case m.OS == "windows":
		return m.LinuxVMHost.Missing
	case m.OS == "darwin" || m.OS == "":
		return m.macWhyNot()
	}
	return "only on a Mac or a Windows machine (this machine runs containers itself)"
}

// linuxVMFix is what someone does once on m so it can run its Linux VM,
// when it can't yet.
func (m Machine) linuxVMFix() string {
	if m.OS == "windows" && m.LinuxVMHost != nil && m.LinuxVMHost.Missing != "" {
		return m.LinuxVMHost.Fix
	}
	return ""
}

func (m Machine) macWhyNot() string {
	switch {
	case m.OS != "darwin":
		return "only on a Mac"
	case m.Arch != "arm64":
		return "needs a Mac with Apple silicon"
	}
	return ""
}

// CapabilityWhyNot says why m can't have the capability key, or "".
func (m Machine) CapabilityWhyNot(key string) string {
	for _, c := range m.Capabilities() {
		if c.Key == key {
			return c.WhyNot
		}
	}
	return "unknown setting " + key
}

// CapabilityFix is what someone does once on m before it can have the
// capability key, or "" when it can, or never will.
func (m Machine) CapabilityFix(key string) string {
	for _, c := range m.Capabilities() {
		if c.Key == key {
			return c.Fix
		}
	}
	return ""
}

// CapabilityOn says whether the capability key is turned on for m.
func (m Machine) CapabilityOn(key string) bool {
	switch key {
	case "windows_vms":
		return m.WindowsVMsOn()
	case "macos_vms":
		return m.MacOSVMsOn()
	case "linux_vm":
		return m.LinuxVMOn()
	}
	return false
}

// TotalGPUMemMB is the GPU memory a job asking for features can use: on the
// cards with one of the GPU capabilities it asked for, or on every card when
// it asked for none (a bare --gpu-mem).
func (m Machine) TotalGPUMemMB(features ...string) int {
	var want []string
	for _, f := range features {
		if f = GPUCapability(f); IsGPUCapability(f) {
			want = append(want, f)
		}
	}
	total := 0
	for _, g := range m.GPUs {
		if len(want) == 0 || g.HasAnyCap(want...) {
			total += g.MemMB
		}
	}
	return total
}

// Job is a single unit of work submitted by an agent or CLI.
type Job struct {
	Isolation   string   `json:"isolation,omitempty"`
	ID          string   `json:"id"`
	Command     string   `json:"command"`
	WorkDir     string   `json:"work_dir,omitempty"`
	WorkSubdir  string   `json:"work_subdir,omitempty"` // Relative subdir inside shipped repo snapshot
	Env         []string `json:"env,omitempty"`         // Explicit plain K=V pairs from --env (secrets stay in [secrets])
	GitCommit   string   `json:"git_commit,omitempty"`
	RepoID      string   `json:"repo_id,omitempty"`
	SnapshotRef string   `json:"snapshot_ref,omitempty"`
	BaseRef     string   `json:"base_ref,omitempty"`    // the default branch's commit, shipped beside the snapshot
	BaseBranch  string   `json:"base_branch,omitempty"` // its name, e.g. main: checkouts get origin/<it>
	// WithDirs are the other local repositories the job builds against, as
	// the submitter asked for them (takt run --with, takt.yml with:):
	// absolute paths on the submitting machine. ShipProject ships each one
	// and records it in With.
	WithDirs []string   `json:"with_dirs,omitempty"`
	With     []WithRepo `json:"with,omitempty"`
	// RepoPath is where the job's own checkout sits under its job's root,
	// slash-separated, when it has With repositories beside it ("app");
	// "" when the checkout is the root itself.
	RepoPath     string         `json:"repo_path,omitempty"`
	PrepareCmd   string         `json:"prepare_cmd,omitempty"`   // takt.yml prepare: runs before the job in its container or VM
	WindowsSetup string         `json:"windows_setup,omitempty"` // takt.yml windows.setup: what the project's Windows image gets
	WindowsEnv   []string       `json:"windows_env,omitempty"`   // takt.yml windows.env, as sorted NAME=value
	Container    *Container     `json:"container,omitempty"`     // Set when the job runs in a Docker container
	Artifacts    []string       `json:"artifacts,omitempty"`
	Detached     bool           `json:"detached,omitempty"`    // True for `takt run --detach`; false for a waiting `takt run`
	Canary       string         `json:"canary,omitempty"`      // run with this staged takt build (deploy canary)
	NoCache      bool           `json:"no_cache,omitempty"`    // run afresh: attach to no identical job, and run a failed Windows setup again
	Labels       []string       `json:"labels,omitempty"`      // what it is (labels.go): only machines that accept them all get it
	InsideJobs   []string       `json:"inside_jobs,omitempty"` // the jobs its takt run was started in, whose labels it gets (coord/labels.go)
	Seats        map[string]int `json:"seats,omitempty"`       // the seats it holds while anything of it runs (seats.go)
	Rerun        string         `json:"rerun,omitempty"`       // always, before-start or never (rerun.go); "" is always
	Launch       *Launch        `json:"launch,omitempty"`      // its launch permission, for a policy other than always
	// Starting: it is placed, and its command hasn't started yet.
	Starting bool `json:"starting,omitempty"`
	// Permit is the coordinator's word on its attempt's start, where its
	// worker asks for it.
	Permit *Permit `json:"permit,omitempty"`
	// Withdrawn: it was cancelled before anything of it started, and never
	// will start.
	Withdrawn bool `json:"withdrawn,omitempty"`
	// Missing are the machines that lack the program its command begins with.
	Missing      map[string]MissingProgram `json:"missing,omitempty"`
	ForwardPorts []int                     `json:"forward_ports,omitempty"` // ports its submitter wants to reach (takt run --forward)
	SubmitterPID int                       `json:"submitter_pid,omitempty"`
	WaitReason   string                    `json:"wait_reason,omitempty"` // Populated live in Status() for queued jobs
	WaitRoom     string                    `json:"wait_room,omitempty"`   // with WaitReason: what the machines it could use lack, when only room holds it (no job-specific needs)
	WaitShort    string                    `json:"wait_short,omitempty"`  // with WaitReason: it in a few words for the dashboard ("workstation full · server full", "needs cuda")
	WaitsOn      []string                  `json:"waits_on,omitempty"`    // with WaitReason: the machines it waits for that Takt gave up waking, so the dashboard asks a person to turn them on
	// With WaitReason: nothing ends the wait by itself; a person has to
	// change a setting, set a machine up or bring one back.
	WaitNeedsPerson bool              `json:"wait_needs_person,omitempty"`
	Here            bool              `json:"here,omitempty"`         // --here: runs on the submitting machine, in its working directory as it is
	NoImage         bool              `json:"no_image,omitempty"`     // its project has no image, so Takt made it --here (the dashboard says so)
	PinMachine      string            `json:"pin_machine,omitempty"`  // operator-only: Takt's own tools (the canary) run a job on one machine
	Submitter       string            `json:"submitter,omitempty"`    // the joined machine a job came from over HTTPS (empty over the coordinator's socket); set from the caller's token, never from the request
	Project         string            `json:"project,omitempty"`      // Repo or folder basename (e.g. "myapp")
	RequestedBy     string            `json:"requested_by,omitempty"` // Requesting agent/session (e.g. "Claude Code (w1:pBV)", "Antigravity")
	SecretNames     []string          `json:"secret_names,omitempty"`
	SealedSecrets   map[string]string `json:"-"` // In-memory only: machineName -> base64 NaCl sealed box; never persisted.
	Borrowed        map[string]string `json:"-"` // Beside UnderSeat: the attempts it has its seats from, by seat.
	UnderSeat       bool              `json:"-"` // In-memory only, set by the coordinator for placement: a job that holds a seat may wait for it, so it goes first (coord/seatinside.go).
	SealedFor       []string          `json:"-"` // In-memory only, set by the coordinator for placement: the machines holding a box of its secrets. nil places it anywhere.
	Kind            string            `json:"kind"`
	// Family is what its command runs and the features it needs ("bin/rails
	// test +browser"): a job whose name has no history yet is sized from
	// its project's jobs of the same family.
	Family string `json:"family,omitempty"`
	// SizedFrom says where Takt took its size from when it asked for none:
	// its own runs, or similar jobs; "" for the default.
	SizedFrom     string    `json:"sized_from,omitempty"`
	NamedJob      string    `json:"named_job,omitempty"` // the takt.yml job it runs (takt run <name>)
	Needs         Needs     `json:"needs"`
	Priority      Priority  `json:"priority"`
	GroupID       string    `json:"group_id,omitempty"`
	DedupeKey     string    `json:"dedupe_key,omitempty"`
	TimeoutSec    int       `json:"timeout_sec,omitempty"`
	State         JobState  `json:"state"`
	Machine       string    `json:"machine,omitempty"` // the physical machine that runs it, never a VM in it
	VM            string    `json:"vm,omitempty"`      // the VM it runs in on Machine ("macOS VM", "Linux VM", "Windows VM"), "" when on Machine itself
	ExitCode      int       `json:"exit_code"`
	Reason        string    `json:"reason,omitempty"`
	WasteCause    string    `json:"waste_cause,omitempty"` // fail_fast, infra, timeout, cancelled, interrupted
	Retries       int       `json:"retries"`
	Requeues      int       `json:"requeues,omitempty"`    // times it went back to the queue because its machine was stopped, or its link failed as it was starting
	AskedCores    int       `json:"asked_cores,omitempty"` // the cores it asked for, when a machine granted fewer
	TriedMachines []string  `json:"tried_machines,omitempty"`
	TriedAt       time.Time `json:"tried_at,omitempty"` // when the last of TriedMachines failed it
	PeakMemMB     int       `json:"peak_mem_mb,omitempty"`
	PeakGPUMemMB  int       `json:"peak_gpu_mem_mb,omitempty"` // the most GPU memory its processes held, where its machine measures it
	SidecarPeakMB int       `json:"sidecar_peak_mb,omitempty"` // compose sidecars' measured peak, summed
	OOMKills      int       `json:"oom_kills,omitempty"`       // its processes the kernel killed at its memory cap while it went on
	// RanContainers says a container client (docker, podman) ran among its
	// processes: the containers' memory and cores weren't measured, so its
	// run sizes nothing and its result says so.
	RanContainers bool `json:"ran_containers,omitempty"`
	// ContainersCounted says the containers it started ran in a slice of
	// its own (a --here job on Linux), so their memory and cores are in
	// what it used: its run sizes it, and its result says so.
	ContainersCounted bool   `json:"containers_counted,omitempty"`
	ReservedMemMB     int    `json:"reserved_mem_mb,omitempty"`
	ReservedCores     int    `json:"reserved_cores,omitempty"`
	MemClampMB        int    `json:"mem_clamp_mb,omitempty"` // Memory it runs with because no eligible machine could give what it asked
	ClampNote         string `json:"clamp_note,omitempty"`
	// HoldMemMB is the memory it is promised until it exits, under the held
	// memory policy: use above it raises it, nothing lowers it. MemLimitMB
	// is where it is stopped, when that isn't its size.
	HoldMemMB    int     `json:"hold_mem_mb,omitempty"`
	GuessFloorMB int     `json:"-"` // a queued job's HoldMemMB is a guess: it may start with less, down to this, and grow
	MemLimitMB   int     `json:"mem_limit_mb,omitempty"`
	PlaceNote    string  `json:"place_note,omitempty"` // why it runs in a VM while a machine that needs none is in the fleet
	AvgCPUCores  float64 `json:"avg_cpu_cores,omitempty"`
	PeakCPUCores float64 `json:"peak_cpu_cores,omitempty"`
	ShipSec      float64 `json:"ship_sec,omitempty"`
	PrepareSec   float64 `json:"prepare_sec,omitempty"`
	CheckoutSec  float64 `json:"checkout_sec,omitempty"` // checking the snapshot out on its machine, where that is a step of its own (a Windows job)
	// SetupSec is how long building the project's Windows image took (or,
	// while it builds, the most it may take): the job's timeout doesn't
	// count it.
	SetupSec float64 `json:"setup_sec,omitempty"`
	// Step is what a running job does before its command, when that takes
	// a while: "Windows image" while its project's image is got or built.
	Step       string  `json:"step,omitempty"`
	RunSec     float64 `json:"run_sec,omitempty"`
	SizingHint string  `json:"sizing_hint,omitempty"`
	// FailHints include recovery advice for missing artifacts.
	FailHints  []string  `json:"fail_hints,omitempty"`
	AttachedTo string    `json:"attached_to,omitempty"`
	LogPath    string    `json:"log_path,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	StartedAt  time.Time `json:"started_at"`
	EndedAt    time.Time `json:"ended_at"`

	// LinkWait is the machine whose link failed as the job was starting
	// there: back in the queue, it waits for that machine to reconnect.
	// LinkRequeues counts those trips since LinkFailedSince, the first.
	LinkWait        string    `json:"link_wait,omitempty"`
	LinkRequeues    int       `json:"link_requeues,omitempty"`
	LinkFailedSince time.Time `json:"link_failed_since,omitempty"`
}

// WithRepo is another local repository a job builds against, shipped
// beside its own checkout and checked out where it sits relative to it on
// the submitting machine, so relative paths between them (a Cargo [patch]
// with path = "../lib") resolve the same in the job.
type WithRepo struct {
	Dir         string `json:"dir"`  // its folder on the submitting machine
	Path        string `json:"path"` // its place under the job's root, slash-separated ("lib")
	RepoID      string `json:"repo_id"`
	SnapshotRef string `json:"snapshot_ref"`
	Commit      string `json:"commit"` // the snapshot: its HEAD with uncommitted and untracked files
	// Submodule says it is a submodule of the job's own checkout, placed
	// inside it rather than beside it.
	Submodule bool `json:"submodule,omitempty"`
}

// Name is what the job's TAKT_WITH_<NAME> variable calls it: its folder's
// name in capitals, with anything but letters and digits as _.
func (w WithRepo) Name() string { return WithEnvName(w.Path) }

// WithEnvName is the name of the variable that holds where the
// repository at slash-separated path p is in a job: TAKT_WITH_ and its
// folder's name in capitals ("fast-frame" is TAKT_WITH_FAST_FRAME).
func WithEnvName(p string) string {
	base := p
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	var b strings.Builder
	b.WriteString("TAKT_WITH_")
	for _, r := range strings.ToUpper(base) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Attempt numbers one run of the job: each infra retry and each trip back
// to the queue starts a new one, so a run never shares its scope, container,
// or worker log with the one before it.
func (j Job) Attempt() int { return j.Retries + j.Requeues }

// Where says where j runs or ran, as people read it: its machine, with the
// VM it runs in there ("tower (Windows VM)").
func (j Job) Where() string {
	if j.VM == "" || j.Machine == "" {
		return j.Machine
	}
	return j.Machine + " (" + j.VM + ")"
}

// WindowsSetupFeature is what a KVM host offers when its worker builds a
// project's Windows image the way this build does. A job whose project
// declares one goes only to such hosts: an older worker would ignore the
// setup and boot the bare base image, or replay a setup failure its own
// pre-setup caused. It changes with the pre-setup or the image's key.
const WindowsSetupFeature = "windows-setup-2"

// WindowsDeclared says whether the job's project declares what its Windows
// jobs need (takt.yml windows.setup or windows.env): such jobs run in a VM
// from the project's own Windows image.
func (j Job) WindowsDeclared() bool { return j.WindowsSetup != "" || len(j.WindowsEnv) > 0 }

// Deadline is when the job times out: TimeoutSec after it started, not
// counting the build of its project's Windows image. Zero means never.
func (j Job) Deadline() time.Time {
	if j.TimeoutSec <= 0 || j.StartedAt.IsZero() {
		return time.Time{}
	}
	return j.StartedAt.Add(time.Duration(j.TimeoutSec)*time.Second + time.Duration(j.SetupSec*float64(time.Second)))
}

// UsageSummary returns a human-readable summary of what a finished job used vs what it asked.
func (j Job) UsageSummary() string {
	var parts []string
	// Kills at the cap that the reason doesn't already name: a job that
	// passed with some of its processes killed.
	if j.OOMKills > 0 && !strings.Contains(j.Reason, "memory cap") {
		if j.OOMKills == 1 {
			parts = append(parts, "1 process killed at its memory cap")
		} else {
			parts = append(parts, fmt.Sprintf("%d processes killed at its memory cap", j.OOMKills))
		}
	}
	if j.PeakMemMB > 0 {
		if j.Needs.MemMB > 0 {
			if j.ReservedMemMB > 0 && j.ReservedMemMB < j.Needs.MemMB {
				parts = append(parts, fmt.Sprintf("used %s of %s asked (reserved %s learned, capped at %s)",
					fmtMemShort(j.PeakMemMB), fmtMemShort(j.Needs.MemMB), fmtMemShort(j.ReservedMemMB), fmtMemShort(j.Needs.MemMB)))
			} else {
				parts = append(parts, fmt.Sprintf("used %s of %s asked", fmtMemShort(j.PeakMemMB), fmtMemShort(j.Needs.MemMB)))
			}
		} else if j.ReservedMemMB > 0 && j.SizedFrom != "" {
			parts = append(parts, fmt.Sprintf("used %s of %s reserved (%s)", fmtMemShort(j.PeakMemMB), fmtMemShort(j.ReservedMemMB), j.SizedFrom))
		} else if j.ReservedMemMB > 0 {
			parts = append(parts, fmt.Sprintf("used %s of %s reserved", fmtMemShort(j.PeakMemMB), fmtMemShort(j.ReservedMemMB)))
		} else {
			parts = append(parts, fmt.Sprintf("used %s RAM", fmtMemShort(j.PeakMemMB)))
		}
		if j.ContainersCounted {
			parts[len(parts)-1] += " (with the containers it started)"
		} else if j.RanContainers {
			parts[len(parts)-1] += " (not counting the containers it started)"
		}
	}
	if j.PeakGPUMemMB > 0 {
		if j.Needs.GPUMemMB > 0 {
			parts = append(parts, fmt.Sprintf("%s of %s GPU memory asked", fmtMemShort(j.PeakGPUMemMB), fmtMemShort(j.Needs.GPUMemMB)))
		} else {
			parts = append(parts, fmtMemShort(j.PeakGPUMemMB)+" GPU memory")
		}
	}
	if j.AvgCPUCores > 0 || j.PeakCPUCores > 0 {
		asked := j.Needs.Cores
		if j.ReservedCores > asked {
			asked = j.ReservedCores
		}
		if asked <= 0 {
			asked = 1
		}
		if j.PeakCPUCores > j.AvgCPUCores+0.3 {
			parts = append(parts, fmt.Sprintf("%.1f of %d cores (peak %.1f)", j.AvgCPUCores, asked, j.PeakCPUCores))
		} else {
			parts = append(parts, fmt.Sprintf("%.1f of %d cores", j.AvgCPUCores, asked))
		}
	}
	if !j.StartedAt.IsZero() && !j.EndedAt.IsZero() && j.EndedAt.After(j.StartedAt) {
		dur := j.EndedAt.Sub(j.StartedAt).Seconds()
		parts = append(parts, fmtDurShort(dur))
	}
	if j.ShipSec > 0 || j.SetupSec > 0 || j.CheckoutSec > 0 || j.PrepareSec > 0 || j.RunSec > 0 {
		var phases []string
		if j.SetupSec > 0 && !j.EndedAt.IsZero() {
			phases = append(phases, "Windows image "+fmtDurShort(j.SetupSec))
		}
		if j.ShipSec > 0 {
			phases = append(phases, "ship "+fmtDurShort(j.ShipSec))
		}
		if j.CheckoutSec > 0 {
			phases = append(phases, "checkout "+fmtDurShort(j.CheckoutSec))
		}
		if j.PrepareSec > 0 {
			phases = append(phases, "prepare "+fmtDurShort(j.PrepareSec))
		}
		if j.RunSec > 0 {
			phases = append(phases, "run "+fmtDurShort(j.RunSec))
		}
		if len(phases) > 0 {
			parts = append(parts, "["+strings.Join(phases, ", ")+"]")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	s := strings.Join(parts, ", ")
	if j.Machine != "" {
		s += " on " + j.Machine
	}
	return s
}

func fmtMemShort(mb int) string {
	if mb >= 1024 {
		g := float64(mb) / 1024.0
		if mb%1024 == 0 {
			return fmt.Sprintf("%dG", mb/1024)
		}
		return fmt.Sprintf("%.1fG", g)
	}
	return fmt.Sprintf("%dM", mb)
}

func fmtDurShort(sec float64) string {
	if sec < 60 {
		return fmt.Sprintf("%.1fs", sec)
	}
	m := int(sec) / 60
	s := int(sec) % 60
	return fmt.Sprintf("%dm%02ds", m, s)
}

// HistoryStats summarizes measured performance for (project, kind, machine).
type HistoryStats struct {
	Project       string  `json:"project,omitempty"`
	Kind          string  `json:"kind"`
	Machine       string  `json:"machine"`
	Family        string  `json:"family,omitempty"`    // its command and features (Job.Family)
	Samples       int     `json:"samples"`             // passing runs (durations)
	SizeRuns      int     `json:"size_runs,omitempty"` // runs that teach sizing (see store.TeachesSizing)
	P50Sec        float64 `json:"p50_sec"`
	PeakMemMB     int     `json:"peak_mem_mb"`
	P95MemMB      int     `json:"p95_mem_mb"`
	P50MemMB      int     `json:"p50_mem_mb,omitempty"`      // an ordinary run's peak
	P50GPUMemMB   int     `json:"p50_gpu_mem_mb,omitempty"`  // an ordinary run's peak GPU memory, over the runs that measured any
	SidecarPeakMB int     `json:"sidecar_peak_mb,omitempty"` // highest compose sidecar total measured
	FailedPeakMB  int     `json:"failed_peak_mb,omitempty"`  // highest peak of failed runs (store.FailedRaisesSize): it may raise the size, never set it
	CapKillMB     int     `json:"cap_kill_mb,omitempty"`     // highest memory cap a run was killed at: its peak is that cap, not what it needed
	P95AvgCores   float64 `json:"p95_avg_cores"`             // p95 of each run's average cores: what it keeps busy, not its bursts
	PassCount     int     `json:"pass_count"`
	InfraFails    int     `json:"infra_fails"`
}

// StatusSummary is returned by takt status and the MCP status tool.
// Upload is one snapshot the coordinator is receiving for a job that is
// about to be submitted.
type Upload struct {
	Name        string    `json:"name,omitempty"`
	Project     string    `json:"project,omitempty"`
	Priority    Priority  `json:"priority"`
	Submitter   string    `json:"submitter,omitempty"`    // the machine it comes from
	RequestedBy string    `json:"requested_by,omitempty"` // the agent or person
	StartedAt   time.Time `json:"started_at"`
	Bytes       int64     `json:"bytes"`
	// TotalBytes is the submitter's estimate of the whole upload, 0 when it
	// had none: git writes a bundle as it goes, so nobody knows its size
	// before the last byte.
	TotalBytes int64 `json:"total_bytes,omitempty"`
	// What it waits for, as a queued job says it: the coordinator fills
	// these in from the counts above (Progress, UploadReason).
	WaitShort  string `json:"wait_short,omitempty"`
	WaitReason string `json:"wait_reason,omitempty"`
}

// Progress says how far the upload is, in as few words as a queue row has
// room for: "upload 42%", or "upload 312 MB" without an estimate.
func (u Upload) Progress() string {
	if u.TotalBytes > 0 {
		// An estimate can fall short: never claim an upload still running is done.
		return fmt.Sprintf("upload %d%%", min(99, u.Bytes*100/u.TotalBytes))
	}
	if u.Bytes < 1<<20 {
		return "upload starting"
	}
	if u.Bytes < 1<<30 {
		return fmt.Sprintf("upload %d MB", u.Bytes>>20)
	}
	return fmt.Sprintf("upload %.1f GB", float64(u.Bytes)/(1<<30))
}

// UploadReason is why an uploading job waits, as one sentence.
func UploadReason(u Upload) string {
	size := func(n int64) string {
		if n < 1<<30 {
			return fmt.Sprintf("%d MB", n>>20)
		}
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	sent := size(u.Bytes) + " sent"
	if u.TotalBytes > 0 {
		sent = size(u.Bytes) + " of about " + size(max(u.Bytes, u.TotalBytes))
	}
	from := ""
	if u.Submitter != "" {
		from = " from " + u.Submitter
	}
	return "uploading its files" + from + " to the coordinator (" + sent + "): it can start once they are there"
}

type StatusSummary struct {
	PanelActions       bool            `json:"panel_actions,omitempty"` // local dashboard order and event actions
	Admin              bool            `json:"admin,omitempty"`         // the machine that asked may change the fleet (it is trusted)
	CoordinatorVersion string          `json:"coordinator_version,omitempty"`
	Draining           bool            `json:"draining,omitempty"` // takt drain: no new job starts until the coordinator restarts
	Machines           []MachineStatus `json:"machines"`
	Running            []Job           `json:"running"`
	Queued             []Job           `json:"queued"`
	// Uploads are jobs whose files are still on their way here: they are
	// submitted once the files have arrived, so they are no jobs yet.
	Uploads         []Upload           `json:"uploads,omitempty"`
	Recent          []Job              `json:"recent"`
	MedianSubmitSec float64            `json:"median_submit_sec"`
	P90SubmitSec    float64            `json:"p90_submit_sec"`
	WasteHours      map[string]float64 `json:"waste_hours"`
	DedupeHits      int                `json:"dedupe_hits"`
	// Events is what happened outside jobs that someone may want to know
	// (an image build that failed), newest first, until dismissed.
	Events []Event `json:"events"`
	// Order is the order someone dragged the machines into on the
	// dashboard, first to last; Machines come in it, within their group
	// (see SortMachines).
	Order []string `json:"order"`
	// Pairs are machines asking to join through the installer, waiting
	// for someone to approve them with their code.
	Pairs []PairPending `json:"pairs,omitempty"`
	// AgentsTaught says whether a coding agent of the people Takt runs for
	// on the coordinator's machine has Takt's skill, so a new session of
	// it knows Takt.
	AgentsTaught bool `json:"agents_taught,omitempty"`
	// CoordinatorGitFix is how to install git on the coordinator's machine
	// when it has none: it takes no project's snapshot without it, so no
	// job from a project starts. Empty when it has git.
	CoordinatorGitFix string `json:"coordinator_git_fix,omitempty"`
}

// PairPending is a machine asking to join, as status shows it.
type PairPending struct {
	Code    string    `json:"code"`
	Machine string    `json:"machine"`
	OS      string    `json:"os,omitempty"`
	From    string    `json:"from,omitempty"`
	At      time.Time `json:"at"`
}

// Event is one line of the dashboard's event log: a machine's background
// work that failed, say, and when it tries again. Retryable ones can be
// started again now (POST /api/events/{id}/retry).
type Event struct {
	ID        int64     `json:"id"`
	Machine   string    `json:"machine"`
	Kind      string    `json:"kind"` // "image": the Windows image
	Text      string    `json:"text"`
	At        time.Time `json:"at"`
	Retryable bool      `json:"retryable,omitempty"`
}

// VRAMBar describes one dedicated GPU. Number follows the GPU list,
// including gaps for cards that share system RAM.
type VRAMBar struct {
	Name      string `json:"name"`
	Number    int    `json:"number,omitempty"`
	TotalMB   int    `json:"total_mb"`
	UsedMB    int    `json:"used_mb"`
	HeldMB    int    `json:"held_mb,omitempty"`
	UsageOnly bool   `json:"usage_only,omitempty"` // No per-card scheduling estimate.
	Reserved  bool   `json:"reserved,omitempty"`   // Legacy pooled reservations, never a card.
}

// VRAMReadings reports physical usage independently of job attribution.
func (m Machine) VRAMReadings() []VRAMBar {
	var bars []VRAMBar
	for i, g := range m.GPUs {
		if g.Shared || g.MemMB <= 0 {
			continue
		}
		bar := VRAMBar{Name: g.Model, TotalMB: g.MemMB, UsedMB: min(max(g.MemUsedMB, 0), g.MemMB), UsageOnly: true}
		if len(m.GPUs) > 1 {
			bar.Number = i + 1
		}
		bars = append(bars, bar)
	}
	return bars
}

type MachineStatus struct {
	Machine
	VRAM          []VRAMBar `json:"vram,omitempty"`
	ReservedCores int       `json:"reserved_cores"`
	ReservedMemMB int       `json:"reserved_mem_mb"`
	RunningJobs   int       `json:"running_jobs"`
	// InteractiveOn is m.InteractiveMode(); InteractiveCores and InteractiveMemMB are what
	// Takt keeps unbooked there for the person using it.
	InteractiveOn    bool `json:"interactive_on,omitempty"`
	InteractiveCores int  `json:"interactive_cores,omitempty"`
	InteractiveMemMB int  `json:"interactive_mem_mb,omitempty"`
	// KeepCores and KeepMemMB are what Interactive mode keeps there, on or
	// off, and SleepAfterSec how long auto-sleep waits, for its menu on
	// the dashboard.
	KeepCores     int `json:"keep_cores,omitempty"`
	KeepMemMB     int `json:"keep_mem_mb,omitempty"`
	SleepAfterSec int `json:"sleep_after_sec,omitempty"`
	// SleepWhyNot says what keeps Takt from sleeping and waking it, for a
	// machine other than the coordinator's own that can't; "" when it can.
	SleepWhyNot string `json:"sleep_why_not,omitempty"`
	// Runs is what the machine can run besides containers and what is on
	// (Machine.Capabilities), for its menu on the dashboard.
	Runs []Capability `json:"capabilities,omitempty"`
}

// ImageRepo is the registry repository a project's built images are pushed
// to: "takt/<project>", lower case, with runs of other characters folded to
// one dash so it is a valid OCI name.
func ImageRepo(project string) string {
	var b strings.Builder
	sep := false
	for _, r := range strings.ToLower(project) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if sep && b.Len() > 0 {
				b.WriteByte('-')
			}
			sep = false
			b.WriteRune(r)
		} else {
			sep = true
		}
	}
	if b.Len() == 0 {
		return "takt/project"
	}
	return "takt/" + b.String()
}

// BuiltImageRepo is the registry repository of the image j runs in when the
// worker builds it from the project's Dockerfile, or "" when it doesn't.
func (j Job) BuiltImageRepo() string {
	if j.Container == nil || j.Container.Dockerfile == "" {
		return ""
	}
	project := j.Container.Project
	if project == "" {
		project = j.RepoID
	}
	return ImageRepo(project)
}
