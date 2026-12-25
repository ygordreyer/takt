package sched

import (
	"fmt"
	"time"

	"takt.now/takt/internal/model"
)

// ClampAfter is how long a request that fits a machine's size, but not what it
// has free, waits before it is clamped to what the machine has.
const ClampAfter = 2 * time.Minute

// MemCeilingMB is the most memory m can realistically give j: what is free
// now plus what Takt's own jobs there hold (they end), less the headroom
// admission keeps. A container job in a Docker VM gets the VM's memory.
func MemCeilingMB(m model.Machine, u Usage, j model.Job) int {
	if InDockerVM(m, j) {
		if m.VMJobsMeasured {
			return VMBudgetMB(m)
		}
		return m.Docker.MemMB
	}
	headroom := memHeadroomMB(m)
	ceiling := m.MemTotalMB - headroom
	if m.MemMeasured {
		// What its jobs really hold, not what they reserved.
		return min(ceiling, JobsBudgetMB(m))
	}
	if nativeMemoryReady(m, u, j) {
		return min(ceiling, max(m.MemAvailMB+u.nativeUseMB-headroom, 0))
	}
	if m.MemAvailMB > 0 {
		hostHeld := u.MemMB - u.VMMemMB
		if hostHeld < 0 {
			hostHeld = 0
		}
		if live := m.MemAvailMB + hostHeld - headroom; live < ceiling || ceiling <= 0 {
			ceiling = live
		}
	}
	return ceiling
}

// ClampNeeds shrinks a request no eligible machine could ever satisfy to the
// most the best of them can give, so it runs instead of waiting forever. It
// returns the needs to admit with and a note saying what was clamped, or the
// needs unchanged and "" when something can fit them (or nothing is online to
// judge by, or the best ceiling is too small to be worth running in).
func ClampNeeds(machines []model.Machine, used map[string]Usage, j model.Job, n model.Needs, now time.Time) (model.Needs, string) {
	if j.HoldMemMB > 0 {
		return clampHeld(machines, used, j, n, now)
	}
	probe := n
	probe.MemMB = 0
	probe.Cores = 1
	bestMem, bestMemOn, hardBest := 0, "", 0
	bestCores, bestCoresOn := 0, ""
	for _, m := range machines {
		if !MachineFitsStatic(m, j, probe, now) {
			continue
		}
		hard := m.MemTotalMB - memHeadroomMB(m)
		if InDockerVM(m, j) {
			hard = m.Docker.MemMB
		}
		if hard > hardBest {
			hardBest = hard
		}
		if c := MemCeilingMB(m, used[m.Name], j); c > bestMem {
			bestMem, bestMemOn = c, m.Name
		}
		if c := bookableCores(m); c > bestCores {
			bestCores, bestCoresOn = c, m.Name
		}
	}
	if bestMemOn == "" {
		return n, ""
	}
	var notes []string
	// Beyond every machine's size it can never fit; beyond what they have free
	// it might, once other programs let go, so it waits ClampAfter first.
	impossible := n.MemMB > hardBest
	waited := !j.CreatedAt.IsZero() && now.Sub(j.CreatedAt) >= ClampAfter
	// Takt's own guess for a job it has never seen, which the job didn't
	// ask for, isn't worth waiting for: a first `takt run -- echo` on a
	// small machine waited two minutes for 2 GB it never needed.
	guessed := j.Needs.MemMB == 0 && n.MemMB == DefaultMemMB
	if n.MemMB > bestMem && bestMem >= MinLearnedMemMB && (impossible || waited || guessed) {
		clamped := (bestMem / 256) * 256
		// Its own guess, made smaller, is no news to the person: a first
		// `takt run -- echo hello` opened with a paragraph on memory, and a
		// first Windows job with "4096MB asked" (a Windows job's least).
		// Only a size the job asked for is worth a word. A job that needs
		// more is stopped at the cap, which says so, and runs again with
		// more.
		if j.Needs.MemMB > 0 {
			notes = append(notes, fmt.Sprintf("%dMB asked is more than any eligible machine can give, so it runs with %dMB, the most %s can (memory cap too)", n.MemMB, clamped, bestMemOn))
		}
		n.MemMB = clamped
	}
	// Elastic grants go down to half the asked cores; past twice the biggest
	// machine nothing could ever start it.
	if bestCores > 0 && (n.Cores+1)/2 > bestCores {
		notes = append(notes, fmt.Sprintf("%d cores asked, %s has %d, so it runs with %d", n.Cores, bestCoresOn, bestCores, bestCores))
		n.Cores = bestCores
	}
	if len(notes) == 0 {
		return n, ""
	}
	note := notes[0]
	if len(notes) > 1 {
		note += "; " + notes[1]
	}
	return n, note
}

// MemMaxMB is the most memory m will ever give one job like j, by the
// accounting placement uses and the dashboard shows (memory reserved of
// its RAM): its RAM less the memory admission keeps really free there
// (Interactive mode's, else the system's headroom), or its Docker VM's
// memory for a container job in one. why words that limit for people.
func MemMaxMB(m model.Machine, j model.Job) (mb int, why string) {
	if InDockerVM(m, j) && m.Docker.MemMB > 0 {
		return m.Docker.MemMB, fmt.Sprintf("the memory of its Linux VM, which container jobs run in (%s of its RAM)", fmtGB(m.MemTotalMB))
	}
	kept := "kept free for the system"
	if m.InteractiveMode() {
		kept = "kept free for interactive use"
	}
	h := max(memHeadroomMB(m), m.SafetyMemMB)
	return m.MemTotalMB - h, fmt.Sprintf("its %s of RAM less the %s Takt %s", fmtGB(m.MemTotalMB), fmtGB(h), kept)
}

// MemLimit is the most memory any machine that could run j will ever give
// it, online or not (MemMaxMB), on which machine, and why that much. ok is
// false when no known machine could run j at all.
func MemLimit(machines []model.Machine, j model.Job) (limitMB int, on, why string, ok bool) {
	for _, m := range machines {
		if m.MemTotalMB <= 0 || !FeaturesFit(m, j, j.Needs) || !fitsDocker(m, j, model.Needs{}) {
			continue
		}
		if usable, w := MemMaxMB(m, j); usable > limitMB || !ok {
			limitMB, on, why, ok = usable, m.Name, w, true
		}
	}
	return limitMB, on, why, ok
}

// RefuseOversized says why j can never run, or "": it asks for more memory
// than any machine that could run it will ever have. Its numbers are the
// ones placement and the dashboard use, and it says which limit binds.
func RefuseOversized(machines []model.Machine, j model.Job) string {
	asked := j.Needs.MemMB
	limit, on, why, ok := MemLimit(machines, j)
	if asked <= 0 || !ok || asked <= limit {
		return ""
	}
	now := ""
	for _, m := range machines {
		if m.Name == on && m.Online && m.MemAvailMB > 0 && !InDockerVM(m, j) {
			now = fmt.Sprintf(" (right now %s of it is free)", fmtGB(m.MemAvailMB))
		}
	}
	return fmt.Sprintf("%s asked, but no machine that can run this job ever has that much: the most one job gets is %s on %s, %s%s. Ask for at most %dM, or leave --mem out to size it from history",
		fmtGB(asked), fmtGB(limit), on, why, now, limit)
}
