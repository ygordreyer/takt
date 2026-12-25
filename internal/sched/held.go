package sched

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"takt.now/takt/internal/model"
)

// The held memory policy (memory_policy: held). A job is promised its
// memory when it starts (model.Job.HoldMemMB) and keeps the promise until
// it exits: a build that sits flat for ten minutes and then doubles still
// finds its room. A quiet period never lowers a promise, use above it
// raises it, and nobody is promised room that is promised already. So
// admission takes, on every machine:
//
//	room = what is free now, less the headroom,
//	       less what each running job may still take of its promise
//
// A job carries its promise, so everything here follows from the job: one
// without a promise is sized and counted as Takt always has.

// HoldAfter is how long a job waits for memory before room is kept for it:
// from then on, jobs behind it in the queue start on that machine only
// where the older one still fits beside them.
const HoldAfter = time.Minute

// DefaultNativeLimitMB is the least memory a native macOS or Windows job
// may reach before it is stopped, whatever it was promised.
const DefaultNativeLimitMB = 24 * 1024

// Promise is the memory to promise j before it starts: what it asked (or
// more, when its runs used more), else its own runs, else its project's
// runs of the same family, each the largest peak plus 25%, else firstMB,
// for a command nobody has seen run.
func Promise(j model.Job, history map[string]model.HistoryStats, firstMB int) int {
	j.HoldMemMB, j.MemClampMB = 0, 0
	side := SidecarMemMB(j, history)
	if j.WindowsJob() && !j.Needs.NativeWindows() {
		// It may run in a VM, whose use nothing measures.
		if j.Needs.MemMB > 0 {
			firstMB = j.Needs.MemMB
		}
		return max(firstMB, MinWindowsVMMemMB) + side
	}
	learned, _, runs, _ := LearnedNeeds(j, history)
	mem := learned
	switch {
	case j.Needs.MemMB > 0:
		mem = max(j.Needs.MemMB, learned)
	case learned > 0 && runs > 0:
	default:
		// A failed run alone may have stopped before the real work: it
		// raises the size, never sets it.
		mem = max(familyPromise(j, history), learned)
		if mem == learned {
			mem = max(firstMB, learned)
		}
	}
	return mem + side
}

// familyPromise sizes j by the largest peak among its project's other jobs
// of the same family, or 0 with no measured run of them.
func familyPromise(j model.Job, history map[string]model.HistoryStats) int {
	if j.Family == "" || j.Project == "" {
		return 0
	}
	peak := 0
	for _, h := range history {
		if h.Family == j.Family && h.Project == j.Project && h.SizeRuns > 0 {
			peak = max(peak, h.PeakMemMB, h.P95MemMB, h.FailedPeakMB)
			if h.CapKillMB > 0 {
				peak = max(peak, CapKillStep(h.CapKillMB)*4/5) // the margin below brings it back to the step
			}
		}
	}
	if peak == 0 {
		return 0
	}
	return max(withMemMargin(peak), DefaultMemMB)
}

// holdNeeds is n, the needs of j as sized from history, with the memory j
// was promised instead.
func holdNeeds(j model.Job, n model.Needs) model.Needs {
	if j.HoldMemMB <= 0 {
		return n
	}
	n.MemMB = j.HoldMemMB
	n.SidecarMemMB = min(n.SidecarMemMB, n.MemMB/2)
	n.TypicalMemMB = n.MemMB // no part of a promise is a surprise that may be lent out
	return n
}

// heldLimitMB is the memory all jobs on m may be promised together.
func heldLimitMB(m model.Machine) int {
	return max(m.MemTotalMB-memHeadroomMB(m), 0)
}

// heldFreeMB is what a job on m can really take now, or 0 when m doesn't
// say: the least of what is available, what nothing holds (macOS) and what
// Windows still commits, which refuses an allocation past its limit
// however much memory is free.
func heldFreeMB(m model.Machine) int {
	free := 0
	for _, mb := range []int{m.MemAvailMB, m.MemUnusedMB, m.CommitAvailMB} {
		if mb > 0 && (free == 0 || mb < free) {
			free = mb
		}
	}
	return free
}

// heldRoomMB is the memory on m that nobody uses and nobody was promised.
func heldRoomMB(m model.Machine, u Usage) int {
	room := heldLimitMB(m) - u.MemMB
	if free := heldFreeMB(m); free > 0 {
		room = min(room, free-memHeadroomMB(m)-u.openMB)
	}
	return max(room, 0)
}

// heldCeilingMB is what j could be promised on m if every job there ended.
func heldCeilingMB(m model.Machine, u Usage, j model.Job) int {
	ceiling := heldLimitMB(m)
	if free := heldFreeMB(m); free > 0 {
		ceiling = min(ceiling, free+u.useMB-memHeadroomMB(m))
	}
	if InDockerVM(m, j) {
		ceiling = min(ceiling, VMBudgetMB(m))
	}
	return max(ceiling, 0)
}

// refuseHeld is refuseNow's memory and GPU part for a job with a promise.
func refuseHeld(m model.Machine, u Usage, j model.Job, n model.Needs) Refusal {
	if room := heldRoomMB(m, u); m.MemTotalMB > 0 && room < n.MemMB {
		have := fmtOf(room, m.MemTotalMB)
		if room > 0 && fmtGB(room) == fmtGB(n.MemMB) {
			have = fmt.Sprintf("%.1f GB of %s", float64(room)/1024, fmtGB(m.MemTotalMB))
		}
		return Refusal{State: have + " memory neither used nor promised", Need: fmtGB(n.MemMB), Busy: true}
	}
	if InDockerVM(m, j) && m.Docker.MemMB > 0 && m.Docker.MemMB-u.VMMemMB < n.MemMB {
		return Refusal{State: "Linux VM has " + fmtOf(m.Docker.MemMB-u.VMMemMB, m.Docker.MemMB) + " memory free", Need: fmtGB(n.MemMB), Busy: true}
	}
	if m.MemPSI >= MaxMemPSI {
		return Refusal{State: fmt.Sprintf("memory pressure %.0f%%", m.MemPSI), Busy: true}
	}
	return refuseGPU(m, u, n)
}

// clampHeld is ClampNeeds for a job with a promise. What a job asked for
// is never made smaller. A size Takt chose that no machine can give, now
// that every one has been looked at (or not for ClampAfter), becomes all
// the largest of them can: that much fits there only while nothing else
// runs, so such jobs run there one at a time.
func clampHeld(machines []model.Machine, used map[string]Usage, j model.Job, n model.Needs, now time.Time) (model.Needs, string) {
	mem := n.MemMB
	if j.Needs.MemMB <= 0 {
		probe := n
		probe.MemMB, probe.Cores = 0, 1
		most, size := 0, 0
		for _, m := range machines {
			if WakeableForWork(m) {
				m = awakeAs(m)
			}
			if !MachineFitsStatic(m, j, probe, now) {
				continue
			}
			most = max(most, heldCeilingMB(m, used[m.Name], j))
			whole := heldLimitMB(m)
			if InDockerVM(m, j) {
				whole = min(whole, m.Docker.MemMB)
			}
			size = max(size, whole)
		}
		waited := !j.CreatedAt.IsZero() && now.Sub(j.CreatedAt) >= ClampAfter
		least := MinLearnedMemMB
		if mem <= size {
			least = max(least, mem/4) // a machine that could give it all is only busy with other things: worth some wait
		}
		if mem > most && (mem > size || waited) && most >= least {
			mem = most / 256 * 256
		}
	}
	// Its cores are judged as any job's.
	j.HoldMemMB, n.MemMB = 0, 0
	n, note := ClampNeeds(machines, used, j, n, now)
	n.MemMB, n.TypicalMemMB = mem, mem
	n.SidecarMemMB = min(n.SidecarMemMB, mem/2)
	return n, note
}

// NativeLimitMB is the memory at which m stops j, which was promised
// promiseMB: apart from the promise, so a first run that needs more than
// its guess may grow while the machine has room (the worker stops it when
// the machine has none left). 0 where the limit is the job's size as ever:
// in a container or a VM, and on Linux, whose kernel holds the jobs.
func NativeLimitMB(m model.Machine, j model.Job, promiseMB, leastMB int) int {
	if j.HoldMemMB <= 0 || j.Container != nil || j.VM != "" || InWindowsVM(m, j) ||
		m.OS != "windows" && !(m.OS == "darwin" && (j.Here || MacHostJob(m, j.Needs))) {
		return 0
	}
	if leastMB <= 0 {
		leastMB = DefaultNativeLimitMB
	}
	limit := max(2*promiseMB, leastMB)
	if m.MemTotalMB > 0 {
		limit = min(limit, heldLimitMB(m))
	}
	return max(limit, promiseMB)
}

// KeepFreeMB is the memory Takt keeps really free on m.
func KeepFreeMB(m model.Machine) int { return memHeadroomMB(m) }

// keptRoom is the room kept this round for jobs that have waited HoldAfter
// for memory, so small jobs that keep coming can't keep a big one waiting
// for good. A machine is still shared meanwhile: a younger job starts there
// when the older one would fit beside it and every other job started since.
// So the older one waits only for what ran before its turn.
type keptRoom struct {
	snap Snapshot
	at   map[string]*machineHold
}

type machineHold struct {
	job       string // the oldest job it is kept for
	needMB    int    // kept for all of them
	since     time.Time
	ceilingMB int
	newMB     int // promised to jobs started since
}

func (h *machineHold) leftMB() int { return h.ceilingMB - h.newMB - h.needMB }

// keep keeps room for j, which found none, on the machine that has the
// most to give it once the jobs that ran before its turn end.
func (k *keptRoom) keep(used map[string]Usage, j model.Job, n model.Needs, now time.Time) {
	if j.HoldMemMB <= 0 || j.CreatedAt.IsZero() || now.Sub(j.CreatedAt) < HoldAfter {
		return
	}
	since := j.CreatedAt.Add(HoldAfter)
	var best *machineHold
	bestOn := ""
	for _, m := range k.snap.Machines {
		if !MachineFitsStatic(m, j, n, now) {
			continue
		}
		u := used[m.Name]
		if heldRoomMB(m, u) >= n.MemMB {
			return // it doesn't wait for memory
		}
		h := k.at[m.Name]
		if h == nil {
			h = &machineHold{job: j.ID, since: since, ceilingMB: heldCeilingMB(m, u, model.Job{})}
			for _, r := range k.snap.Running {
				if r.Machine == m.Name && r.AttachedTo == "" && !r.StartedAt.Before(since) {
					h.newMB += max(EffectiveNeeds(r, k.snap.History).MemMB, m.JobsMemMB[r.ID])
				}
			}
		}
		if h.ceilingMB < n.MemMB {
			continue
		}
		if best == nil || cmp.Or(cmp.Compare(h.leftMB(), best.leftMB()), cmp.Compare(bestOn, m.Name)) > 0 {
			best, bestOn = h, m.Name
		}
	}
	if best == nil {
		return
	}
	best.needMB += n.MemMB
	if k.at == nil {
		k.at = map[string]*machineHold{}
	}
	k.at[bestOn] = best
}

// from says whether starting a job sized n on m would take room kept there.
func (k *keptRoom) from(m model.Machine, n model.Needs) bool {
	h := k.at[m.Name]
	return h != nil && h.leftMB() < n.MemMB
}

// started counts a job placed on machine this round.
func (k *keptRoom) started(machine string, n model.Needs) {
	if h := k.at[machine]; h != nil {
		h.newMB += n.MemMB
	}
}

// why words the wait of a job that only room kept for others keeps from
// starting, or "".
func (k *keptRoom) why(used map[string]Usage, j model.Job, n model.Needs, now time.Time) string {
	n.Cores = minGrant(n.Cores)
	for _, name := range slices.Sorted(maps.Keys(k.at)) {
		i := slices.IndexFunc(k.snap.Machines, func(m model.Machine) bool { return m.Name == name })
		if m := k.snap.Machines[i]; k.from(m, n) && MachineFitsNow(m, used[name], j, n, now) {
			return fmt.Sprintf("the memory left on %s is kept for job %s, which has waited longer", name, k.at[name].job)
		}
	}
	return ""
}

// slotsLost is how many jobs of slotMB fewer m could take after a job of
// memMB: known small jobs go where they cost no unknown one its place.
func slotsLost(m model.Machine, u Usage, memMB, slotMB int) int {
	if slotMB <= 0 {
		return 0
	}
	room := heldRoomMB(m, u)
	return room/slotMB - max(room-memMB, 0)/slotMB
}
