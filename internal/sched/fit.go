package sched

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/program"
)

// Whether a job fits a machine is decided in one place: refuseStatic for
// what holds whatever runs there (it is online, has the features, is big
// enough), refuseNow for room at the moment. Placement asks whether they
// refuse; the wait reason words their refusal. So the two can't drift.

// Refusal is why a job can't start on a machine right now, in parts the
// dashboard and the wait reason compose: State is what the machine is like
// ("0 of 24 cores free"), Need what the job asks of it ("6"), and Busy says
// the machine only lacks room at the moment, so it can take the job later.
// The zero Refusal means the job fits.
type Refusal struct {
	State string
	Need  string
	Busy  bool
}

// String words the refusal on its own: "0 of 24 cores free, needs 6".
func (r Refusal) String() string {
	if r.Need == "" {
		return r.State
	}
	return r.State + ", needs " + r.Need
}

// Usage is what the jobs placed on a machine hold there.
type Usage struct {
	Cores    int
	MemMB    int
	VMMemMB  int // held by container jobs in the machine's Docker VM (macOS)
	GPUMemMB int
	Jobs     int
	MacJobs  int // jobs in macOS VMs (Apple allows two)
	WinJobs  int // jobs in Windows VMs
	// On a machine whose worker measures its jobs (Machine.MemMeasured):
	// CountedMB is what the jobs there count for by the room they really
	// take, and CushionMB the most any one of them may still grow beyond
	// that (see countMem).
	CountedMB int
	CushionMB int
	// The same for the container jobs in a Docker VM whose jobs are
	// measured (Machine.VMJobsMeasured), against the VM's memory.
	VMCountedMB int
	VMCushionMB int
	// Native jobs have measurements and individual caps, with no shared
	// ceiling. Their measurements apply when the other jobs are native too.
	nativeJobs, nativeUseMB, nativeCountedMB, nativeCushionMB int
	nativeMissing                                             bool
	// useMB is what the jobs there hold now, and openMB what they may still
	// take of what they were promised (held.go).
	useMB, openMB int
	// GPUCushionMB is the GPU memory the jobs that started within
	// GPUYoungFor are expected to take and don't hold yet (see refuseGPU).
	GPUCushionMB int
	// fresh are cores placed in this planning round, after the machine's
	// last CPU reading, so that reading doesn't show them yet.
	fresh int
	// settling are jobs that started within CPUSettle: the machine's CPU
	// pressure doesn't show their load yet.
	settling int
	// newest is how long ago the last of the jobs there started.
	newest time.Duration
}

// add is u with j placed on m, holding n with cores of its cores. A job
// about to start counts as a young one that hasn't shown its size yet.
func (u Usage) add(m model.Machine, j model.Job, n model.Needs, cores int) Usage {
	c, s := countMem(m, j, n, 0, 0)
	u = u.place(m, j, n, cores).count(m, j, c, s)
	u.openMB += n.MemMB
	if nativeMeasuredJob(m, j) {
		u.nativeJobs++
		u.nativeCountedMB += c
		u.nativeCushionMB = max(u.nativeCushionMB, s)
	}
	u.GPUCushionMB += gpuMeasuredNeedMB(m, n)
	u.newest = 0
	return u
}

// place is add without what the job counts for in memory.
func (u Usage) place(m model.Machine, j model.Job, n model.Needs, cores int) Usage {
	u.Cores += cores
	u.MemMB += n.MemMB
	if InDockerVM(m, j) {
		u.VMMemMB += n.MemMB
	}
	u.GPUMemMB += n.GPUMemMB
	u.Jobs++
	if m.OS == "darwin" && !MacHostJob(m, n) && isMacVMJob(j) {
		u.MacJobs++
	}
	if InWindowsVM(m, j) {
		u.WinJobs++
	}
	return u
}

// count is u with j on m counting for counted MB that may grow by
// surprise: against its Docker VM's memory for a container job in one,
// else against the machine's.
func (u Usage) count(m model.Machine, j model.Job, counted, surprise int) Usage {
	if InDockerVM(m, j) {
		u.VMCountedMB += counted
		u.VMCushionMB = max(u.VMCushionMB, surprise)
		return u
	}
	u.CountedMB += counted
	u.CushionMB = max(u.CushionMB, surprise)
	return u
}

// VMBudgetMB is the memory the container jobs in m's Docker VM may use
// together: the VM's, less a tenth (512 MB at least) for its own system.
func VMBudgetMB(m model.Machine) int {
	if m.Docker == nil {
		return 0
	}
	return max(m.Docker.MemMB-max(m.Docker.MemMB/10, 512), 0)
}

// YoungFor is how long a running job counts for at least what an ordinary
// run of it uses, whatever it uses so far: it hasn't grown to its size yet.
const YoungFor = 5 * time.Minute

// UseMarginPct is added to a job's measured memory when it counts by it.
const UseMarginPct = 10

// typicalMemMB is what an ordinary run of a job sized n uses: never more
// than n.MemMB, and all of it when nothing says less.
func typicalMemMB(n model.Needs) int {
	if n.TypicalMemMB > 0 && n.TypicalMemMB < n.MemMB {
		return n.TypicalMemMB
	}
	return n.MemMB
}

// countMem is what job j, sized n and running for age on m with useMB
// measured (0: not measured yet), counts for on a machine that measures
// its jobs, and how far it may still grow beyond that:
//
//   - a job in a VM holds the VM's memory, whatever it uses of it;
//   - a job running YoungFor or longer counts at what it uses plus a
//     margin, and is expected to stay there;
//   - a younger one, or one not measured, counts at an ordinary run's
//     size (or its use plus the margin, when that is more), and may still
//     grow to its worst run's.
//
// Takt keeps room for one such surprise at a time, the biggest, not for
// every job's: several jobs rarely have their worst run at once.
func countMem(m model.Machine, j model.Job, n model.Needs, useMB int, age time.Duration) (counted, surprise int) {
	if InWindowsVM(m, j) || j.HoldMemMB > 0 {
		return n.MemMB, 0
	}
	use := useMB + useMB*UseMarginPct/100
	if useMB > 0 && age >= YoungFor {
		// Its sidecars run in cgroups of their own, outside its measure.
		return use + n.SidecarMemMB, 0
	}
	counted = max(typicalMemMB(n), use)
	return counted, max(n.MemMB-counted, 0)
}

// JobsBudgetMB is the memory the jobs on m may use together, on a machine
// that measures them: what is free now and what the jobs already hold,
// less the headroom kept for the system. It moves with what the person
// and their sessions use.
func JobsBudgetMB(m model.Machine) int {
	return max(m.MemAvailMB+m.JobsUseMB-memHeadroomMB(m), 0)
}

// UsageOf is what the running jobs hold on each machine, sized as
// placement sizes them.
func UsageOf(machines []model.Machine, running []model.Job, history map[string]model.HistoryStats, now time.Time) map[string]Usage {
	byName := make(map[string]model.Machine, len(machines))
	for _, m := range machines {
		byName[m.Name] = m
	}
	used := make(map[string]Usage, len(machines))
	for _, r := range running {
		if r.State != model.StateRunning || r.AttachedTo != "" {
			continue // an attached job shares another's run and reserves nothing
		}
		n := EffectiveNeeds(r, history)
		m := byName[r.Machine]
		var age time.Duration
		if !r.StartedAt.IsZero() {
			age = now.Sub(r.StartedAt)
		}
		use := m.JobsMemMB[r.ID]
		if r.HoldMemMB > 0 {
			n.MemMB = max(n.MemMB, use)
		}
		c, s := countMem(m, r, n, use, age)
		u := used[r.Machine].place(m, r, n, n.Cores).count(m, r, c, s)
		u.useMB += use
		u.openMB += max(n.MemMB-use, 0)
		if nativeMeasuredJob(m, r) {
			u.nativeJobs++
			u.nativeUseMB += use
			u.nativeMissing = u.nativeMissing || use <= 0
			u.nativeCountedMB += c
			u.nativeCushionMB = max(u.nativeCushionMB, s)
		}
		if age < GPUYoungFor {
			u.GPUCushionMB += max(gpuMeasuredNeedMB(m, n)-m.JobsGPUMemMB[r.ID], 0)
		}
		if !r.StartedAt.IsZero() && age < CPUSettle {
			u.settling++
		}
		if u.Jobs == 1 || age < u.newest {
			u.newest = age
		}
		used[r.Machine] = u
	}
	return used
}

func nativeMeasuredJob(m model.Machine, j model.Job) bool {
	if !m.NativeMemMeasured || j.Container != nil {
		return false
	}
	return m.OS == "darwin" && (j.Here || MacHostJob(m, j.Needs) && j.VM == "") || NativeWindows(m) && !InWindowsVM(m, j)
}

func nativeMemoryReady(m model.Machine, u Usage, j model.Job) bool {
	return nativeMeasuredJob(m, j) && u.nativeJobs == u.Jobs && !u.nativeMissing && m.MemAvailMB > 0 && m.MemTotalMB > 0
}

// Refuse says why j can't start on m now, or the zero Refusal when it can.
// Its cores are judged as placement's elastic grant judges them: half of
// what it asked is enough to start.
func Refuse(m model.Machine, u Usage, j model.Job, n model.Needs, now time.Time) Refusal {
	if r := refuseStatic(m, j, n, now); r != (Refusal{}) {
		return r
	}
	n.Cores = minGrant(n.Cores)
	return refuseNow(m, u, j, n, now)
}

// UnsealedFor says why a job with secrets can't run on machine name, which
// holds no box of them: the submitter sealed them before it joined.
func UnsealedFor(name string) string {
	return unsealedPrefix + name + " joined; resubmit to use it"
}

const unsealedPrefix = "its secrets were sealed before "

// IsUnsealed says whether a refusal's state is UnsealedFor's.
func IsUnsealed(state string) bool { return strings.HasPrefix(state, unsealedPrefix) }

// MachineFitsStatic says whether j could ever run on m as it is: what
// doesn't depend on the jobs running there.
func MachineFitsStatic(m model.Machine, j model.Job, n model.Needs, now time.Time) bool {
	return refuseStatic(m, j, n, now) == Refusal{}
}

// MachineFitsNow says whether j, with n.Cores cores, starts on m now.
func MachineFitsNow(m model.Machine, u Usage, j model.Job, n model.Needs, now time.Time) bool {
	return refuseStatic(m, j, n, now) == Refusal{} && refuseNow(m, u, j, n, now) == Refusal{}
}

// minGrant is the fewest cores an elastic grant gives a job that asked for
// cores: half, and at least one.
func minGrant(cores int) int {
	return max((cores+1)/2, 1)
}

// refuseSeats says why j's seats can't be held on m: its worker must be
// able to prove that nothing of the job is left (worker/gone.go).
func refuseSeats(m model.Machine, j model.Job) string {
	switch {
	case len(j.Seats) == 0:
		return ""
	case !m.ProvesGone:
		return "can't hold a seat: its Takt is too old to say when a job is all gone"
	case InWindowsVM(m, j), m.OS == "windows" && j.Container != nil:
		return "can't hold a seat for a job in a VM on this machine"
	case !m.LocksSeats && slices.ContainsFunc(slices.Collect(maps.Keys(j.Seats)), func(s string) bool { return m.SeatLock(s) != "" }):
		return "can't take its seat lock: its Takt is too old"
	}
	return ""
}

// SeatLockedState starts the refusal of a machine where somebody has the
// lock folder of a seat the job needs.
const SeatLockedState = "its seat lock is taken"

// refuseSeatLock refuses j while a lock of its seats can't be taken on m. A
// seat it borrows comes with the lock.
func refuseSeatLock(m model.Machine, j model.Job) Refusal {
	for _, seat := range slices.Sorted(maps.Keys(j.Seats)) {
		state, locked := m.SeatLocked[seat]
		if _, borrowed := j.Borrowed[seat]; !locked || borrowed || m.SeatLock(seat) == "" {
			continue
		}
		if state.Trouble != "" {
			return Refusal{State: "can't take its " + seat + " seat lock (" + state.Trouble + ")"}
		}
		return Refusal{State: SeatLockedState + " (" + seat + ": " + state.Held + ")", Busy: true}
	}
	return Refusal{}
}

// refuseStatic judges cores by the elastic grant: a machine with half of
// what the job asks can still run it.
func refuseStatic(m model.Machine, j model.Job, n model.Needs, now time.Time) Refusal {
	n = guessedOn(m, j, n)
	// First, and whatever else is wrong: nothing about such a job is this
	// machine's business.
	if why := m.RefusesLabels(j.Labels); why != "" {
		return Refusal{State: why}
	}
	if why := refuseSeats(m, j); why != "" {
		return Refusal{State: why}
	}
	// Its secrets open only with the keys they were sealed to: a machine
	// that holds no box of them can't run it, however idle (and is never
	// woken for it).
	if j.SealedFor != nil && !slices.Contains(j.SealedFor, m.Name) && m.EphemeralJob == "" {
		return Refusal{State: UnsealedFor(m.Name)}
	}
	switch {
	case StoppedFor(m, j):
		return Refusal{State: "jobs off since " + SinceClock(m.PausedSince, now) + "; it runs jobs once someone turns Run jobs here on"}
	case m.Draining():
		return Refusal{State: "draining since " + SinceClock(m.DrainingSince, now) + "; it takes no new job while the ones running there finish"}
	case m.EphemeralJob != "":
		return Refusal{State: "a Windows job's own VM"} // it runs that job only, never one placed there
	case NoGitFor(m, j):
		// Before sleep: Takt never wakes a machine for a job it would lose.
		return Refusal{State: "needs setup: git isn't installed, and jobs get their code with it (see the note on " + m.Name + ")"}
	case m.LidClosed:
		return Refusal{State: LidClosedState(m, now), Busy: true}
	case m.WontWake() && (m.Asleep() || !m.Online):
		return Refusal{State: m.WontWakeWhy() + "; it takes jobs once it connects again"}
	case m.Asleep():
		return Refusal{State: "asleep since " + m.AsleepSince.Local().Format("15:04") + "; Takt wakes it when work needs it", Busy: true}
	case WaitsForVMs(m) && !j.Here:
		return Refusal{State: MacVMsNotReady(m, j)}
	case m.Off():
		return Refusal{State: OffState(m, now)}
	case !m.Online:
		return Refusal{State: "offline"}
	}
	if triedRecently(j, m, now) {
		return Refusal{State: "already tried after infra failure"}
	}
	if name := m.LacksProgram(j, VMKind(m, j) == "", now); name != "" {
		return Refusal{State: "has no " + name}
	}
	if r := refuseFeatures(m, j, n); r != (Refusal{}) {
		return r
	}
	if !fitsDocker(m, j, n) {
		switch {
		case m.Docker == nil && NativeWindows(m):
			return Refusal{State: windowsLinuxVMState(m)}
		case m.Docker == nil:
			return Refusal{State: NoDockerState(m)}
		case j.Container.GPU && !m.HasFeature("cuda"):
			if why := GPUCapMissing(m, "cuda"); why != "" {
				return Refusal{State: "needs cuda: " + why}
			}
			return Refusal{State: "needs cuda: no NVIDIA GPU here"}
		case len(j.Container.Compose) > 0 && !m.Docker.Compose:
			return Refusal{State: "no docker compose for sidecars"}
		default:
			return dockerTooSmall(m, j, n)
		}
	}
	vmJob := takesOnlyMacJobs(m) && !j.Here && j.Container == nil
	switch {
	case vmJob && !n.Mac():
		return Refusal{State: "a Mac runs only macOS jobs and container jobs (in its Linux VM)"}
	case vmJob && !MacHostJob(m, n) && !m.HasFeature("macos-vm"):
		return Refusal{State: "its macOS image is still downloading", Busy: true}
	case j.WindowsJob() && !m.HasFeature("windows-vm") && !NativeWindows(m) && WindowsImageWhy(m) != "":
		return Refusal{State: WindowsImageWhy(m), Busy: true}
	case j.WindowsJob() && !m.HasFeature("windows-vm") && !NativeWindows(m):
		return Refusal{State: "runs no Windows VMs"}
	}
	if why := nativeWindowsRefusal(m, j); why != "" {
		return Refusal{State: why}
	}
	if why := windowsPlacementRefusal(m, j); why != "" {
		return Refusal{State: why}
	}
	if cores := minGrant(n.Cores); bookableCores(m) < cores {
		if d := InteractiveCores(m); d > 0 {
			return Refusal{State: fmt.Sprintf("has %d cores and keeps %d for interactive use", m.Cores, d), Need: fmt.Sprint(n.Cores)}
		}
		return Refusal{State: fmt.Sprintf("has %d cores", m.Cores), Need: fmt.Sprint(n.Cores)}
	}
	if m.MemTotalMB > 0 && bookableMemMB(m) < n.MemMB {
		if d := InteractiveMem(m); d > 0 {
			return Refusal{State: fmt.Sprintf("has %s memory and keeps %s for interactive use", fmtGB(m.MemTotalMB), fmtGB(d)), Need: fmtGB(n.MemMB)}
		}
		return Refusal{State: fmt.Sprintf("has %s memory in all", fmtGB(m.MemTotalMB)), Need: fmtGB(n.MemMB)}
	}
	if total := m.TotalGPUMemMB(n.Features...); n.GPUMemMB > 0 && total < n.GPUMemMB {
		return Refusal{State: fmt.Sprintf("has %s GPU memory in all", fmtGB(total)), Need: fmtGB(n.GPUMemMB)}
	}
	return Refusal{}
}

// StoppedFor says whether m, not used (Run jobs here off), turns j away. It
// takes only a job sent to it by name (takt run --machine) from the
// coordinator's machine: whoever sits there tests the machine before using
// it for the fleet.
func StoppedFor(m model.Machine, j model.Job) bool {
	return m.Paused() && !PinnedFromCoordinator(m, j)
}

// NoGitFor says whether m, a Linux or macOS machine whose worker has no
// git, would lose j: its code is shipped to the machine as a git snapshot.
// A --here job runs in its folder as it is, and a Windows job's VM gets its
// code itself, so neither needs git there.
func NoGitFor(m model.Machine, j model.Job) bool {
	return m.NoGit() && !j.Here && j.SnapshotRef != "" && !InWindowsVM(m, j)
}

// NoDockerState is the wait line for a container job on m, which has no
// Docker daemon Takt can use: what its worker says is wrong and the
// command that fixes it, when it says.
func NoDockerState(m model.Machine) string {
	for _, r := range m.Readiness {
		if r.What == "Docker" && r.Blocking {
			s := "needs setup (Docker: " + r.Detail + ")"
			if r.Fix != "" {
				s += "; on " + m.Name + ": " + r.Fix
			}
			return s
		}
	}
	return "no Docker daemon"
}

// PinnedFromCoordinator says whether j was sent to m by name (takt run
// --machine) from the coordinator's own machine, over its socket.
func PinnedFromCoordinator(m model.Machine, j model.Job) bool {
	return j.PinMachine != "" && j.Submitter == "" && !j.Here && m.HasFeature("on:"+j.PinMachine)
}

// imageFeatures are features a container job's own image provides: its
// browser runs inside the container, so the host's (or its absence) says
// nothing about whether the job can run there. The worker checks the image
// has one before running the job.
var imageFeatures = map[string]bool{"browser": true, "chrome": true}

// refuseFeatures says which of the features n asks for m lacks. A Mac that
// runs jobs in VMs meets the macOS ones inside its VM, not on its host.
func refuseFeatures(m model.Machine, j model.Job, n model.Needs) Refusal {
	if why := j.LocalMismatch(m.OS); why != "" {
		return Refusal{State: why}
	}
	for _, req := range n.Features {
		// A different worker's hostname can match a joined machine's name.
		// A job bound to its submitter requires the authenticated identity.
		if j.Submitter != "" && req == "on:"+j.Submitter && m.Name != j.Submitter {
			return Refusal{State: "missing feature " + req}
		}
		if j.Container != nil && !j.Here && imageFeatures[req] {
			continue
		}
		if name, ok := program.ToolName(req); ok && VMKind(m, j) != "" {
			return Refusal{State: "runs it in a VM, not where " + name + " is"}
		}
		if req == model.WindowsNative {
			continue // a placement rule, not a feature (windowsPlacementRefusal)
		}
		if req == "macos-native" && n.Sandbox() && MacHostJob(m, n) {
			continue // the host checkout is confined by MXC
		}
		if !j.Here && takesOnlyMacJobs(m) && !nativeMac(m) && !n.Sandbox() && model.MacFeature(req) {
			if (req == "xcode" || req == "ios-simulator") && !m.HasFeature("macos-vm-xcode") {
				return Refusal{State: "its Xcode image is still downloading", Busy: true}
			}
			continue
		}
		if !m.HasFeature(req) {
			if why := GPUCapMissing(m, req); why != "" {
				return Refusal{State: "needs " + model.GPUCapability(req) + ": " + why}
			}
			if why := WindowsImageWhy(m); why != "" && (req == "windows-vm" || req == "windows") {
				return Refusal{State: why, Busy: true} // Windows VMs on, its image not ready yet
			}
			return Refusal{State: "missing feature " + req}
		}
	}
	return Refusal{}
}

// FeaturesFit says whether m has, or is getting (an image still
// downloading), every feature n asks for that j's host must provide.
func FeaturesFit(m model.Machine, j model.Job, n model.Needs) bool {
	r := refuseFeatures(m, j, n)
	return r == Refusal{} || r.Busy
}

// VMDiskGrowingState is why a container job waits while its Mac has its
// Linux VM stopped to grow the VM's disk, a minute or two.
const VMDiskGrowingState = "Linux VM is growing its disk"

// DiskFullState is why a job waits while the disk its machine's jobs write
// to is nearly full: one more could fill it and take the machine down. Its
// worker frees what is Takt's meanwhile.
var DiskFullState = fmt.Sprintf("has less than %d%% of its disk free", paths.MinFreePercent)

func refuseNow(m model.Machine, u Usage, j model.Job, n model.Needs, now time.Time) Refusal {
	n = guessedOn(m, j, n)
	if r := refuseSeatLock(m, j); r != (Refusal{}) {
		return r
	}
	if why := m.CPUStarved(); why != "" {
		return Refusal{State: "CPU " + why, Busy: true}
	}
	turn := overloadTurn(u, j, now)
	if r := refuseOverloaded(m, j, turn, now); r != (Refusal{}) {
		return r
	}
	if InDockerVM(m, j) && m.VMDiskGrowing() {
		return Refusal{State: VMDiskGrowingState, Busy: true}
	}
	if !j.Here && m.DiskFull(paths.MinFreePercent) {
		return Refusal{State: DiskFullState, Busy: true}
	}
	if takesOnlyMacJobs(m) && !MacHostJob(m, n) && isMacVMJob(j) && u.MacJobs >= MaxMacVMs {
		return Refusal{State: "runs two macOS VMs already, the most Apple allows", Busy: true}
	}
	if InWindowsVM(m, j) && u.WinJobs >= MaxWindowsVMs {
		return Refusal{State: fmt.Sprintf("runs %d Windows VMs already, the most Takt runs on one machine", MaxWindowsVMs), Busy: true}
	}
	native := nativeMemoryReady(m, u, j)
	fitsCPU := coresFit(m, u, n)
	if native && m.Cores > 0 && m.CPUUsePct > 0 {
		limit := maxCPUUsePct(m)
		projected := m.CPUUsePct + 100*float64(u.fresh+n.Cores)/float64(m.Cores)
		fitsCPU = projected <= limit || (u.Jobs == 0 && m.CPUUsePct < limit)
		if !fitsCPU && turn && othersFillCPU(m) {
			fitsCPU = true
		}
		if !fitsCPU {
			return Refusal{State: fmt.Sprintf("CPU %.0f%% busy before this job", m.CPUUsePct), Need: fmt.Sprint(n.Cores) + " cores", Busy: true}
		}
	}
	if !fitsCPU {
		if !m.CPUPSIMeasured {
			free := max(bookableCores(m)-u.Cores, 0)
			busy := ""
			if free > 0 && m.CPUUsePct > 0 {
				// Free cores it won't use: the CPU is what is busy. With none
				// free, the reservations say it all.
				busy = fmt.Sprintf(" and CPU %.0f%% busy", m.CPUUsePct)
			}
			if d := InteractiveCores(m); d > 0 {
				busy += fmt.Sprintf(", %d more kept for interactive use", d)
			}
			return Refusal{State: fmt.Sprintf("%d of %d cores free%s", free, m.Cores, busy), Need: fmt.Sprint(n.Cores), Busy: true}
		}
		state := fmt.Sprintf("CPU %.0f%% busy", m.CPUUsePct)
		switch {
		case InteractiveCores(m) > 0:
			state += fmt.Sprintf(", %d cores kept for interactive use", InteractiveCores(m))
		case m.CPUPSI >= MaxCPUPressure:
			state += fmt.Sprintf(", and its work waits for a CPU %.0f%% of the time", m.CPUPSI)
		default:
			state += ", and a job that just started there hasn't shown its load yet"
		}
		return Refusal{State: state, Busy: true}
	}
	if j.HoldMemMB > 0 {
		return refuseHeld(m, u, j, n)
	}
	if m.MemMeasured {
		// By measured room: what the running jobs count for, an ordinary
		// run of this one and room for the biggest surprise among them all
		// must fit in the jobs' budget.
		typ := typicalMemMB(n)
		spare := max(u.CushionMB, n.MemMB-typ)
		budget := JobsBudgetMB(m)
		if free := budget - u.CountedMB; free < typ+spare {
			need := fmtGB(typ)
			if spare > 0 {
				need += " plus " + fmtGB(spare) + " spare for a bigger run"
			}
			return Refusal{State: fmtOf(max(free, 0), budget) + " of the memory for jobs free", Need: need, Busy: true}
		}
		if m.MemPSI >= MaxMemPSI {
			return Refusal{State: fmt.Sprintf("memory pressure %.0f%%", m.MemPSI), Busy: true}
		}
		return refuseGPU(m, u, n)
	}
	if native {
		// Add back only the memory our running jobs are known to hold.
		// Host free memory already reflects everything outside those jobs.
		budget := max(min(m.MemAvailMB+u.nativeUseMB, m.MemTotalMB)-memHeadroomMB(m), 0)
		typ := typicalMemMB(n)
		spare := max(u.nativeCushionMB, n.MemMB-typ)
		if free := budget - u.nativeCountedMB; free < typ+spare {
			need := fmtGB(typ)
			if spare > 0 {
				need += " plus " + fmtGB(spare) + " spare for a bigger run"
			}
			return Refusal{State: fmtOf(max(free, 0), budget) + " of the memory for jobs free", Need: need, Busy: true}
		}
		if m.MemPSI >= MaxMemPSI {
			return Refusal{State: fmt.Sprintf("memory pressure %.0f%%", m.MemPSI), Busy: true}
		}
		return refuseGPU(m, u, n)
	}
	// A container job in a measured Docker VM goes by the VM's room below:
	// the VM holds its memory on the host whatever its jobs reserve.
	vmMeasured := InDockerVM(m, j) && m.VMJobsMeasured
	if free := bookableMemMB(m) - u.MemMB; !vmMeasured && m.MemTotalMB > 0 && free < n.MemMB {
		have := fmtOf(free, m.MemTotalMB)
		if free > 0 && fmtGB(free) == fmtGB(n.MemMB) {
			// "16 GB free, needs 16 GB" reads as if it fits: show the
			// fraction that's missing.
			have = fmt.Sprintf("%.1f GB of %s", float64(free)/1024, fmtGB(m.MemTotalMB))
		}
		if d := InteractiveMem(m); d > 0 {
			return Refusal{State: have + " memory unreserved, " + fmtGB(d) + " more kept for interactive use", Need: fmtGB(n.MemMB), Busy: true}
		}
		return Refusal{State: have + " memory unreserved", Need: fmtGB(n.MemMB), Busy: true}
	}
	// What is really free must cover the job and the headroom. A container
	// job in a Docker VM uses the VM's memory, which the host counts as taken.
	headroom := memHeadroomMB(m)
	if vmMeasured {
		// By what the VM's jobs really use, as on a machine that measures
		// its jobs: an ordinary run and room for the biggest surprise.
		typ := typicalMemMB(n)
		spare := max(u.VMCushionMB, n.MemMB-typ)
		budget := VMBudgetMB(m)
		if free := budget - u.VMCountedMB; budget > 0 && free < typ+spare {
			need := fmtGB(typ)
			if spare > 0 {
				need += " plus " + fmtGB(spare) + " spare for a bigger run"
			}
			return Refusal{State: "Linux VM has " + fmtOf(max(free, 0), budget) + " of the memory for jobs free", Need: need, Busy: true}
		}
	} else if InDockerVM(m, j) {
		if m.Docker.MemMB > 0 && m.Docker.MemMB-u.VMMemMB < n.MemMB {
			return Refusal{State: "Linux VM has " + fmtOf(m.Docker.MemMB-u.VMMemMB, m.Docker.MemMB) + " memory free", Need: fmtGB(n.MemMB), Busy: true}
		}
	} else if m.MemAvailMB > 0 && m.MemAvailMB < n.MemMB+headroom {
		kept := " kept for the system"
		if m.InteractiveMode() {
			kept = " kept for interactive use"
		}
		return Refusal{State: fmtGB(m.MemAvailMB) + " memory free right now", Need: fmtGB(n.MemMB) + " plus " + fmtGB(headroom) + kept, Busy: true}
	}
	if m.MemPSI >= MaxMemPSI {
		return Refusal{State: fmt.Sprintf("memory pressure %.0f%%", m.MemPSI), Busy: true}
	}
	return refuseGPU(m, u, n)
}

// InDockerVM reports a container job on a machine whose Docker runs in a VM:
// a Mac's Linux VM, or a Windows machine's WSL 2 distro.
func InDockerVM(m model.Machine, j model.Job) bool {
	return j.Container != nil && (m.OS == "darwin" || NativeWindows(m)) && m.Docker != nil
}

// fitsDocker checks a container job against the machine's Docker engine,
// which on macOS is a VM smaller than the machine.
func fitsDocker(m model.Machine, j model.Job, n model.Needs) bool {
	if j.Container == nil {
		return true
	}
	if m.Docker == nil {
		return false
	}
	// A devcontainer's hostRequirements.gpu means cuda: Docker's NVIDIA
	// runtime alone isn't enough (it outlives a card that moved away).
	if j.Container.GPU && !m.HasFeature("cuda") {
		return false
	}
	if len(j.Container.Compose) > 0 && !m.Docker.Compose {
		return false
	}
	if m.Docker.CPUs > 0 && m.Docker.CPUs < minGrant(n.Cores) {
		return false
	}
	return m.Docker.MemMB <= 0 || m.Docker.MemMB >= n.MemMB
}

// dockerTooSmall says which of the Docker engine's limits a container job
// exceeds. Only a Docker that runs in a VM (macOS) is called a VM: on Linux the
// engine is the host itself, so the limit is the machine's.
func dockerTooSmall(m model.Machine, j model.Job, n model.Needs) Refusal {
	engine := "Docker"
	if InDockerVM(m, j) {
		engine = "Linux VM"
	}
	if cores := minGrant(n.Cores); m.Docker.CPUs > 0 && m.Docker.CPUs < cores {
		return Refusal{State: fmt.Sprintf("%s has %d cores", engine, m.Docker.CPUs), Need: fmt.Sprint(cores)}
	}
	return Refusal{State: fmt.Sprintf("%s has %s memory", engine, fmtGB(m.Docker.MemMB)), Need: fmtGB(n.MemMB)}
}

// RunsKind says whether m runs the kind of work j is, with needs n,
// whatever it is doing now and however busy it is: its features, OS and
// VMs. Fleet capabilities ask it of each machine as it is and as it would
// be after a setting change. A Windows machine without Git for Windows
// runs Windows jobs once someone installs it (nativeWindowsRefusal).
func RunsKind(m model.Machine, j model.Job, n model.Needs) bool {
	switch {
	case m.EphemeralJob != "":
		return false // a Windows job's VM runs its own job only
	case WaitsForVMs(m) && !j.Here:
		return false
	case takesOnlyMacJobs(m) && !j.Here && j.Container == nil && (!n.Mac() || (!MacHostJob(m, n) && !m.HasFeature("macos-vm"))):
		return false // host work stays off a Mac; macOS jobs need its macOS image
	case !FeaturesFit(m, j, n):
		return false
	case j.WindowsJob() && !m.HasFeature("windows-vm") && !NativeWindows(m):
		return false // a Windows job's own VM takes no other job
	case NativeWindows(m) && !j.Here && !j.WindowsJob() && j.Container == nil:
		return false // a Windows machine runs Windows jobs, and container jobs in its Linux VM
	case NativeWindows(m) && j.Container == nil && slices.Contains(n.Features, "linux"):
		return false // its Linux is the VM containers run in, never the machine itself
	case NativeWindows(m) && wslGPUJob(j, n):
		return false // its GPUs are Windows', not its Linux VM's
	case windowsPlacementRefusal(m, j) != "":
		return false // a declared project's jobs in VMs, windows-native on Windows machines
	case j.Container != nil && (m.Docker == nil || (j.Container.GPU && !m.HasFeature("cuda"))):
		return false
	}
	return true
}

// WaitsForVMs says whether m is a Mac that runs jobs in neither VM yet: it
// stays stock (no Homebrew, Docker or Xcode), so it takes no jobs until its
// macOS image or its Linux VM is there.
func WaitsForVMs(m model.Machine) bool {
	return m.OS == "darwin" && !takesOnlyMacJobs(m)
}

// MacVMsNotReady says why a Mac whose VMs aren't ready yet (WaitsForVMs)
// can't take j, in a newcomer's words: a container job waits for its
// Linux VM, any other for its macOS VM, each with the download under way
// when the Mac reports one, or the setting that turns it on.
func MacVMsNotReady(m model.Machine, j model.Job) string {
	for _, r := range m.Readiness {
		if r.What == model.VMsUnsupportedWhat {
			return "this Mac can't run VMs: " + r.Detail
		}
	}
	progress := func(what string) string {
		for _, r := range m.Readiness {
			if r.What == what && r.Detail != "" {
				return ": " + r.Detail
			}
		}
		return ""
	}
	if j.Container != nil {
		if !m.LinuxVMOn() {
			return "it runs container jobs in its Linux VM, which is off (takt machine set " + m.Name + " --linux-vm on)"
		}
		return "its Linux VM is getting ready" + progress("Linux VM image") + " (the first time takes a few minutes)"
	}
	if !m.MacOSVMsOn() {
		return "it runs macOS jobs in VMs, which are off (takt machine set " + m.Name + " --macos on)"
	}
	return "its macOS VM is getting ready" + progress("macOS image") + " (the first time, a download of about 71 GB)"
}

// MacHostJob distinguishes MXC from a guest on a Mac offering both.
// A worker in VM mode never accepts a bare native request.
func MacHostJob(m model.Machine, n model.Needs) bool {
	return nativeMac(m) || m.OS == "darwin" && n.Sandbox() && m.HasFeature("mxc")
}

func nativeMac(m model.Machine) bool {
	return m.OS == "darwin" && m.MacOSVMs == nil && m.HasFeature("macos-native")
}

// Macs accept shipped macOS jobs and Linux containers.
func takesOnlyMacJobs(m model.Machine) bool {
	return m.OS == "darwin" && (nativeMac(m) || m.HasFeature("mxc") || m.HasFeature("macos-vm") || m.Docker != nil)
}

// isMacVMJob says whether j would run in a macOS VM on a Mac (not in its
// Linux VM): Apple's two-VM limit counts these.
func isMacVMJob(j model.Job) bool {
	return j.Container == nil && !j.Here // a --here job runs on the Mac itself
}

// MaxMacVMs is how many macOS VMs one Mac may run at once.
const MaxMacVMs = 2

// MaxWindowsVMs is how many Windows VMs one KVM host runs at once, and a
// Windows VM's least memory and cores (Windows 11's minimum).
const (
	MaxWindowsVMs     = 2
	MinWindowsVMMemMB = 4096
	MinWindowsVMCores = 2
)

// TriedAvoidFor is how long a job keeps off a machine an attempt of it
// failed on for the machine's sake: long enough for another machine to
// take it, never so long that it waits for good while that machine idles.
const TriedAvoidFor = 10 * time.Minute

// triedRecently says whether j failed on m less than TriedAvoidFor ago.
func triedRecently(j model.Job, m model.Machine, now time.Time) bool {
	if j.TriedAt.IsZero() || now.Sub(j.TriedAt) >= TriedAvoidFor {
		return false
	}
	for _, tried := range j.TriedMachines {
		if tried == m.Name {
			return true
		}
	}
	return false
}

// On a machine that measures its CPU pressure (Linux), cores are shared
// by the kernel, not reserved: a job may run on every core, and its cores
// are only its weight. So a job starts by what the machine measures. Up
// to MaxCPUUsePct of CPU use it simply takes a job. Past that the CPU is
// busy, which by itself harms nothing: the machine then takes one more
// job at a time, each after the last has shown its load (CPUSettle),
// while its CPU pressure, the share of the time work waits for a CPU,
// stays under MaxCPUPressure.
const (
	MaxCPUPressure = 30.0
	CPUSettle      = 15 * time.Second
)

// coresFit says whether m's CPU has room for a job of n.Cores now.
func coresFit(m model.Machine, u Usage, n model.Needs) bool {
	if !m.CPUPSIMeasured {
		return coresFitBooked(m, u, n)
	}
	total := m.Cores
	if total <= 0 {
		return true
	}
	// The last reading plus what this round already placed, plus this job.
	projected := m.CPUUsePct + 100*float64(u.fresh+n.Cores)/float64(total)
	if projected <= maxCPUUsePct(m) {
		return true
	}
	return InteractiveCores(m) == 0 && m.CPUPSI < MaxCPUPressure && u.fresh == 0 && u.settling == 0
}

// CPUOvercommit is how far past its cores a machine's reservations may go
// while its real CPU use stays under MaxCPUUsePct. Cores are a weight, not a
// cap: an overcommitted machine runs jobs a little slower, never kills them,
// and a higher priority keeps its larger weight.
const (
	CPUOvercommit = 2.0
	MaxCPUUsePct  = 85.0
)

// coresFitBooked says whether a job's cores fit, on a machine that doesn't
// measure its CPU pressure: within the machine's cores, or
// past them up to CPUOvercommit while measured CPU leaves room for the job.
// In Interactive mode both leave out the cores kept for the person at it: the
// reservations stay within the rest, and measured CPU under their share.
func coresFitBooked(m model.Machine, u Usage, n model.Needs) bool {
	total := m.Cores
	cores := bookableCores(m)
	if total <= 0 || cores-u.Cores >= n.Cores {
		return true
	}
	if float64(u.Cores+n.Cores) > float64(cores)*CPUOvercommit || m.CPUUsePct <= 0 {
		return false
	}
	// The last reading plus what this round already placed, plus this job.
	projected := m.CPUUsePct + 100*float64(u.fresh+n.Cores)/float64(total)
	return projected <= maxCPUUsePct(m)
}

// maxCPUUsePct is the measured CPU use past which m takes no more
// overcommitted jobs: MaxCPUUsePct, or in Interactive mode the bookable share.
func maxCPUUsePct(m model.Machine) float64 {
	limit := MaxCPUUsePct
	if total := m.Cores; total > 0 && InteractiveCores(m) > 0 {
		limit = min(limit, 100*float64(bookableCores(m))/float64(total))
	}
	return limit
}
