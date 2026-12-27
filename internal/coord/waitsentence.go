package coord

import (
	"fmt"
	"strings"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// The dashboard's queue says why a job waits in one sentence about the job
// ("Waits for 6 free cores on a machine with cuda", "Next on gpubox",
// "Waits for builder to wake"); a click shows the full reason, machine by
// machine.

// heldSentence words the scheduler's own reason for holding a job.
func heldSentence(why string) string {
	switch {
	case strings.HasPrefix(why, "waking "):
		on, _, _ := strings.Cut(strings.TrimPrefix(why, "waking "), " (")
		return "Waits for " + on + " to wake"
	case strings.HasPrefix(why, "waits up to ") && strings.Contains(why, ", which has its image ready"):
		rest := strings.TrimPrefix(why, "waits up to ")
		_, rest, _ = strings.Cut(rest, " for ")
		on, _, _ := strings.Cut(rest, ", which")
		return "Waits for " + on + ", which has its image ready"
	case strings.HasPrefix(why, "going back to the queue"):
		return "Going back to the queue"
	}
	short, _, _ := strings.Cut(why, " (")
	short, _, _ = strings.Cut(short, "; ")
	return capFirst(short)
}

// capFirst starts s with a capital letter.
func capFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// lack is what a busy machine is short of for a job, as the queue says it.
type lack int

const (
	lackOther lack = iota
	lackStarting
	lackCores
	lackCPU
	lackMemory
	lackVMMemory
	lackPressure
	lackGPU
	lackDisk
	lackVMDisk
	lackVMSlot
	lackImage
	lackAsleep
	lackLid
	lackOverload
	lackSeatLock
)

// lackOf reads what a machine's busy refusal says it lacks.
func lackOf(r sched.Refusal) lack {
	s := r.State
	switch {
	case strings.HasPrefix(s, "has room"):
		return lackStarting
	case strings.HasPrefix(s, sched.SeatLockedState): // before what its holder may say
		return lackSeatLock
	case strings.HasPrefix(s, sched.OverloadedState):
		return lackOverload
	case strings.Contains(s, "(lid closed)"):
		return lackLid
	case strings.HasPrefix(s, "asleep"):
		return lackAsleep
	case strings.Contains(s, "cores free"):
		return lackCores
	case strings.HasPrefix(s, "CPU "):
		return lackCPU
	case strings.HasPrefix(s, "Linux VM has ") || strings.HasPrefix(s, "its Linux VM has "):
		return lackVMMemory
	case strings.Contains(s, "GPU VRAM") || strings.Contains(s, "GPU memory free"):
		return lackGPU
	case strings.Contains(s, "memory unreserved") || strings.Contains(s, "memory free"), strings.Contains(s, "memory for jobs free"):
		return lackMemory
	case strings.HasPrefix(s, "memory pressure"):
		return lackPressure
	case strings.HasSuffix(s, sched.DiskFullState):
		return lackDisk
	case strings.HasSuffix(s, sched.VMDiskGrowingState):
		return lackVMDisk
	case strings.Contains(s, "VMs already"):
		return lackVMSlot
	case strings.Contains(s, "image"):
		return lackImage
	}
	return lackOther
}

func coresWords(n int) string {
	if n == 1 {
		return "1 free core"
	}
	return fmt.Sprintf("%d free cores", n)
}

func memWords(mb int) string {
	switch {
	case mb < 1024:
		return fmt.Sprintf("%d MB", mb)
	case mb < 10*1024 && mb%1024 != 0:
		return fmt.Sprintf("%.1f GB", float64(mb)/1024)
	default:
		return fmt.Sprintf("%.0f GB", float64(mb)/1024)
	}
}

// oneMachineSentence is why a job waits that only machine label can run.
func oneMachineSentence(label string, r sched.Refusal, n model.Needs) string {
	if r.Busy {
		switch lackOf(r) {
		case lackStarting:
			return "Starts on " + label + " in a moment"
		case lackCores:
			return "Waits for " + coresWords(n.Cores) + " on " + label
		case lackCPU:
			return "Waits for the CPU on " + label
		case lackMemory:
			return "Waits for " + memWords(n.MemMB) + " of memory on " + label
		case lackVMMemory:
			return "Waits for " + memWords(n.MemMB) + " in " + label + "'s Linux VM"
		case lackPressure:
			return "Waits for memory pressure on " + label + " to ease"
		case lackGPU:
			return "Waits for GPU memory on " + label
		case lackDisk:
			return "Waits for disk space on " + label
		case lackVMDisk:
			return "Waits for " + label + "'s Linux VM to grow its disk"
		case lackVMSlot:
			return "Waits for a free VM on " + label
		case lackImage:
			return "Waits for an image to download on " + label
		case lackAsleep:
			return "Waits for " + label + " to wake"
		case lackLid:
			return "Waits for " + label + "'s lid to open"
		case lackOverload:
			return "Waits for " + label + ", which other work overloads"
		case lackSeatLock:
			return "Waits for the seat lock on " + label
		}
		return "Waits for room on " + label
	}
	return awaySentence(label, r)
}

// awaySentence is why a job waits for machine label, which can't take it
// as things are.
func awaySentence(label string, r sched.Refusal) string {
	switch shortState(r) {
	case "asleep":
		return "Waits for " + label + " to wake"
	case "won't wake":
		return "Waits for " + label + ", which won't wake"
	case "jobs off":
		return "Waits for " + label + " to run jobs again"
	case "draining":
		return "Waits for " + label + ", which is draining"
	case "offline":
		return "Waits for " + label + " to come back online"
	case "off":
		return "Waits for " + label + " to be turned on"
	case "failed there once":
		return "Failed on " + label + " once, and no other machine can run it"
	case "joined after its secrets were sealed":
		return "Can't run on " + label + ": it joined after the job's secrets were sealed"
	case "too small":
		return "Too big for " + label + ": needs " + r.Need
	case "starting":
		return "Starts on " + label + " in a moment"
	}
	if lackOf(r) == lackLid {
		return "Waits for " + label + "'s lid to open"
	}
	return "Waits for " + label
}

// severalSentence is why a job waits that several machines could run, each
// refusing it as refusals say.
func severalSentence(could []model.MachineStatus, refusals []sched.Refusal, n model.Needs, asked []string) string {
	where := ""
	if len(asked) > 0 {
		where = " on a machine with " + joinAnd(asked)
	}
	kinds := map[lack]bool{}
	var asleep []string
	busy := 0
	for i, r := range refusals {
		if !r.Busy {
			continue
		}
		busy++
		k := lackOf(r)
		if k == lackStarting {
			return "Starts in a moment"
		}
		if k == lackAsleep || k == lackLid {
			asleep = append(asleep, machineLabelFor(could[i].Machine))
			continue
		}
		if k == lackVMMemory {
			k = lackMemory
		}
		kinds[k] = true
	}
	switch {
	case busy == 0:
		too := 0
		for _, r := range refusals {
			if r.Need != "" {
				too++
			}
		}
		if too == len(refusals) {
			return "Too big for every machine that could run it"
		}
		return "No machine can run it as things are"
	case len(kinds) == 0:
		return "Waits for " + joinOr(asleep) + " to wake"
	case len(kinds) == 1 && kinds[lackCores]:
		return "Waits for " + coresWords(n.Cores) + where
	case len(kinds) == 1 && kinds[lackCPU], len(kinds) == 2 && kinds[lackCPU] && kinds[lackCores]:
		return "Waits for the CPU" + where
	case len(kinds) == 2 && kinds[lackCPU] && kinds[lackMemory]:
		// Different workers have different bottlenecks. Either can admit the job.
		return "Waits for CPU or RAM"
	case len(kinds) == 1 && kinds[lackMemory]:
		return "Waits for " + memWords(n.MemMB) + " of memory" + where
	case len(kinds) == 2 && kinds[lackCores] && kinds[lackMemory]:
		return fmt.Sprintf("Waits for %d %s and %s%s", n.Cores, plural(n.Cores, "core", "cores"), memWords(n.MemMB), where)
	case len(kinds) == 1 && kinds[lackDisk]:
		return "Waits for disk space" + where
	case len(kinds) == 1 && kinds[lackVMSlot]:
		return "Waits for a free VM" + where
	case len(kinds) == 1 && kinds[lackImage]:
		return "Waits for an image to download" + where
	case len(kinds) == 1 && kinds[lackOverload]:
		return "Waits for a machine other work doesn't overload" + where
	case len(kinds) == 1 && kinds[lackSeatLock]:
		return "Waits for a seat lock" + where
	case len(kinds) == 1 && kinds[lackGPU]:
		return "Waits for GPU memory" + where
	}
	return "Waits for capacity"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
