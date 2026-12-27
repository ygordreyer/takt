package coord

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// waitWords is why a queued job waits: in full (why); the room the
// machines it could use lack, when only room holds it and it asked for
// nothing of its own (room: "workstation: 0 of 24 cores free · gpubox:
// ...", which the dashboard says once for every job waiting on it); and in
// one sentence about the job for the dashboard's queue (short: "Waits for
// 6 free cores", "Waits for 4 GB of memory on a machine with cuda", "Next
// on gpubox", "Waits for mac-builder to wake"; see waitsentence.go).
type waitWords struct {
	why, room, short string
	// wontWake names the machines it waits for that Takt gave up waking.
	wontWake []string
	// n is what the job reserves once placed: its learned size, clamped.
	n model.Needs
	// person says nothing ends the wait by itself: no machine that could
	// run it is only short of room, asleep or starting. Someone has to turn
	// a setting on, set a machine up or bring one back.
	person bool
}

// waitWordsFor says why queued job j waits. waking is the scheduler's own
// reason when it holds j (for a machine it wakes, or keeps for it).
func waitWordsFor(j model.Job, machines []model.MachineStatus, used map[string]sched.Usage, waking string, history map[string]model.HistoryStats, draining bool, now time.Time) waitWords {
	plain := make([]model.Machine, len(machines))
	for i, m := range machines {
		plain[i] = m.Machine
	}
	// What it will reserve once placed, whatever keeps it waiting: its
	// card shows this beside the reason.
	n, clampNote := sched.ClampNeeds(plain, used, j, sched.EffectiveNeeds(j, history), now)
	if draining {
		return waitWords{why: "coordinator draining for restart", short: "Waits for the coordinator to restart", n: n}
	}
	if waking != "" {
		return waitWords{why: waking, short: heldSentence(waking), n: n}
	}
	if j.LinkWait != "" && !slices.ContainsFunc(machines, func(m model.MachineStatus) bool { return m.Name == j.LinkWait && m.Online }) {
		short := "waits for " + j.LinkWait + " to reconnect"
		why := j.Reason
		if !strings.HasPrefix(why, short) {
			why = short
		}
		return waitWords{why: why, short: capFirst(short), n: n}
	}
	w := refusalWords(j, n, machines, used, now)
	w.n = n
	if clampNote != "" {
		w.why, w.room = clampNote+"; "+w.why, ""
	}
	return w
}

// refusalWords words what keeps j from the machines that could run it:
// those online (or stopped) with the features it needs.
func refusalWords(j model.Job, n model.Needs, machines []model.MachineStatus, used map[string]sched.Usage, now time.Time) waitWords {
	asked := askedFeatures(n.Features)
	needs := ""
	if len(asked) > 0 {
		needs = "needs " + strings.Join(asked, ", ")
	}
	// withNeeds puts what the job asked for before s, when it asked.
	withNeeds := func(s, sep string) string {
		if needs == "" {
			return s
		}
		return needs + sep + s
	}

	all := make([]model.Machine, len(machines))
	for i, m := range machines {
		all[i] = m.Machine
	}
	// A machine building its Windows image says so first; then a machine
	// that runs it once one of its settings is on names the command.
	if why, ok := sched.WindowsVMWait(all, n.Features); ok && why != sched.WindowsVMsOff {
		short := "Waits for a Windows image"
		if strings.Contains(why, "can't run Windows VMs yet") {
			short = "Waits for a machine set up for Windows VMs"
		}
		return waitWords{why: why, short: short}
	}
	if why, ok := settingWait(all, j, n); ok {
		return waitWords{why: why, short: "Waits for machine setup", person: true}
	}

	var could, stopped []model.MachineStatus
	for _, m := range machines {
		isStopped := sched.StoppedFor(m.Machine, j)
		if (!m.Online && !isStopped) || !sched.FeaturesFit(m.Machine, j, n) {
			continue
		}
		if n.NativeWindows() && !sched.NativeWindows(m.Machine) {
			continue // windows-native is a placement rule, not a feature
		}
		if isStopped {
			stopped = append(stopped, m)
		} else {
			could = append(could, m)
		}
	}
	// Stopped machines come last: what keeps the others busy says more.
	if len(could) == 0 && len(stopped) > 0 {
		names := make([]string, len(stopped))
		for i, m := range stopped {
			names[i] = machineLabelFor(m.Machine)
		}
		// Run jobs here off holds a --here job too (a machine joined
		// --not-used, or one its person stopped): say what turns
		// it on, so a person who sent one there isn't left guessing.
		target, its := "<machine>", "their"
		if len(names) == 1 {
			target, its = names[0], "its"
		}
		return waitWords{
			why:    "waits for " + joinOr(names) + " to run jobs again (" + its + " Run jobs here is off; takt machine set " + target + " --jobs on turns it on)",
			short:  "Waits for " + joinOr(names) + " to run jobs again",
			person: true,
		}
	}
	could = append(could, stopped...)

	if len(could) == 0 {
		// Pinned (--here, the operator) to a machine that is away: say what
		// it is doing.
		for _, f := range n.Features {
			if !strings.HasPrefix(f, "on:") {
				continue
			}
			for _, m := range machines {
				if m.HasFeature(f) {
					label := machineLabelFor(m.Machine)
					r := sched.Refuse(m.Machine, used[m.Name], j, n, now)
					w := waitWords{
						why:    withNeeds("waits for "+label+": "+r.String(), "; "),
						short:  oneMachineSentence(label, r, n),
						person: !r.Busy,
					}
					if m.WontWake() && !m.Online {
						w.wontWake = []string{m.Name}
					}
					return w
				}
			}
		}
		// Only a machine Takt gave up waking could run it: say that, not
		// "waking" it or "no online machine".
		var wontWake, names []string
		for _, m := range machines {
			if m.WontWake() && !m.Online && sched.FeaturesFit(m.Machine, j, n) {
				wontWake = append(wontWake, machineLabelFor(m.Machine))
				names = append(names, m.Name)
			}
		}
		if len(wontWake) > 0 {
			why := "can't be woken by Wake-on-LAN (it didn't come back after " + fmt.Sprint(model.MaxWakeTries) + " tries). Ask the owner to turn it on"
			if len(wontWake) > 1 {
				why = "can't be woken by Wake-on-LAN (none came back after " + fmt.Sprint(model.MaxWakeTries) + " tries). Ask the owner to turn one on"
			}
			return waitWords{
				why:      withNeeds("waits for "+joinOr(wontWake)+": "+why, "; "),
				short:    "Waits for " + joinOr(wontWake) + ", which won't wake",
				wontWake: names,
				person:   true,
			}
		}
		short := "Waits for a machine to come online"
		if needs != "" {
			short = "Waits for a machine with " + joinAnd(asked)
		}
		if why, ok := sched.GPUCapWait(all, n.Features); ok {
			return waitWords{why: why, short: short}
		}
		if why, ok := sched.WindowsWait(all, j, n.Features); ok {
			return waitWords{why: why, short: short}
		}
		if len(n.Features) > 0 {
			return waitWords{why: describeNeeds(n.Features, j.Here) + " (no online machine)", short: short, person: true}
		}
		return waitWords{why: "no online machine", short: short, person: true}
	}

	refusals := make([]sched.Refusal, len(could))
	person := true
	for i, m := range could {
		refusals[i] = sched.Refuse(m.Machine, used[m.Name], j, n, now)
		if refusals[i] == (sched.Refusal{}) {
			refusals[i] = sched.Refusal{State: "has room; starts in a moment", Busy: true}
		}
		// A full disk with no job left on the machine: its worker removed
		// what it could already.
		stuck := refusals[i].State == sched.DiskFullState && used[m.Name].Jobs == 0
		person = person && (!refusals[i].Busy || stuck)
	}

	// One machine can run it (--here, the operator's pin, or the only one
	// with a feature): name it once.
	if len(could) == 1 {
		r := refusals[0]
		if strings.HasPrefix(r.State, "Linux VM ") || strings.HasPrefix(r.State, "Docker ") {
			r.State = "its " + r.State
		}
		label := machineLabelFor(could[0].Machine)
		return waitWords{
			why:    withNeeds("waits for "+label+": "+sched.Refusal{State: r.State, Need: r.Need}.String(), "; "),
			short:  oneMachineSentence(label, r, n),
			person: person,
		}
	}

	// Several could: each one's state, the ones only short of room first
	// (they take it soonest), and what the job needs the first time it
	// differs. The ones that can't take it as things are come last, in
	// short ("laptop: jobs off since 18:01", without what to do about it).
	var parts, roomParts []string
	saidNeed := map[string]bool{}
	for _, busy := range []bool{true, false} {
		for i, m := range could {
			r := refusals[i]
			if r.Busy != busy {
				continue
			}
			label := machineLabelFor(m.Machine)
			state, _, _ := strings.Cut(r.State, "; ")
			if sched.IsUnsealed(r.State) {
				state = r.State // resubmitting is the only way it ever runs there
			}
			part := label + ": " + state
			if r.Need != "" && !saidNeed[r.Need] {
				part += " (needs " + r.Need + ")"
				saidNeed[r.Need] = true
			}
			parts = append(parts, part)
			if r.Busy {
				roomParts = append(roomParts, label+": "+state)
			}
		}
	}
	w := waitWords{why: strings.Join(parts, " · "), person: person}
	if needs == "" && len(roomParts) > 0 {
		w.room = strings.Join(roomParts, " · ")
	}
	w.short = severalSentence(could, refusals, n, asked)
	return w
}

// shortState is a machine's refusal in a word or two: "full", "asleep",
// "off", "jobs off", "draining".
func shortState(r sched.Refusal) string {
	s := r.State
	switch {
	case strings.HasPrefix(s, "asleep"):
		return "asleep"
	case strings.HasPrefix(s, "can't be woken"):
		return "won't wake"
	case strings.HasPrefix(s, "jobs off"):
		return "jobs off"
	case strings.HasPrefix(s, "draining"):
		return "draining"
	case s == "offline":
		return "offline"
	case strings.HasPrefix(s, "off since"):
		return "off"
	case strings.HasPrefix(s, "has room"):
		return "starting"
	case strings.HasPrefix(s, "already tried"):
		return "failed there once"
	case sched.IsUnsealed(s):
		return "joined after its secrets were sealed"
	case strings.HasPrefix(s, "runs ") && strings.Contains(s, "Windows VMs already"):
		return fmt.Sprintf("at its %d Windows VMs", sched.MaxWindowsVMs)
	case r.Busy && strings.HasPrefix(s, sched.SeatLockedState):
		return "seat lock taken"
	case r.Busy && strings.HasSuffix(s, sched.DiskFullState):
		return "disk full"
	case r.Busy && strings.HasSuffix(s, sched.VMDiskGrowingState):
		return "Linux VM growing its disk"
	case r.Busy && (strings.HasPrefix(s, "Linux VM ") || strings.HasPrefix(s, "its Linux VM ")):
		return "Linux VM full"
	case r.Busy && strings.HasPrefix(s, sched.OverloadedState):
		return "overloaded"
	case r.Busy && strings.HasSuffix(s, "memory free right now"):
		// Its reservations may be low: what's short is memory in use
		// outside Takt's jobs, so "full" would read as a contradiction.
		return "low on memory"
	case r.Busy:
		return "full"
	case r.Need != "":
		return "too small"
	}
	return "can't run it"
}

// askedFeatures are the features a job asked for itself, without --here and
// the operator's pin, which the wait reason says by naming the machine.
func askedFeatures(features []string) []string {
	var out []string
	for _, f := range features {
		if !strings.HasPrefix(f, "on:") {
			out = append(out, f)
		}
	}
	return out
}

// joinOr lists names for people: "a", "a or b", "a, b or c".
func joinOr(names []string) string {
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}
