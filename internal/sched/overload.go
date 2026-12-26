package sched

import (
	"fmt"
	"time"

	"takt.now/takt/internal/model"
)

// A machine whose processors other work keeps busy still runs jobs, only
// many times slower. So a job goes to any other machine first, and waits
// OverloadWait for one, or for the overload to pass, which it mostly does
// within minutes. But it can last for hours, and a job may fit nowhere else.
// So after that the least overloaded machine takes it, and each such machine
// one job per OverloadWait, or the next as soon as nothing runs there.
//
// Linux says how long work waits for a CPU, and goes by that (coresFit).

// OverloadWait is how long a job keeps off overloaded machines, and how far
// apart they take jobs.
const OverloadWait = 3 * time.Minute

// ProbeOld is how long a machine that measures its processor may say
// nothing before it counts as overloaded: a worker that gets no processor
// time doesn't answer either. A probe takes a second as a rule.
const ProbeOld = 40 * time.Second

// Overloaded says how other work slows the jobs on m down, or "", and how
// much of a processor one would get, in percent.
func Overloaded(m model.Machine, now time.Time) (why string, share int) {
	if m.CPUPSIMeasured || m.CPUCheck == nil {
		return "", 100
	}
	if quiet := now.Sub(m.LastProbeAt); !m.LastProbeAt.IsZero() && quiet > ProbeOld {
		return "it hasn't said how busy it is for " + quiet.Round(time.Second).String(), 0
	}
	return m.CPUOverloaded()
}

// overloadTurn says whether j has waited long enough to start on an
// overloaded machine with u on it, and none started there just before.
func overloadTurn(u Usage, j model.Job, now time.Time) bool {
	return waitedOutOverload(j, now) && (u.Jobs == 0 || u.newest >= OverloadWait)
}

func waitedOutOverload(j model.Job, now time.Time) bool {
	return !j.CreatedAt.IsZero() && now.Sub(j.CreatedAt) >= OverloadWait
}

func refuseOverloaded(m model.Machine, j model.Job, turn bool, now time.Time) Refusal {
	why, _ := Overloaded(m, now)
	if why == "" || turn {
		return Refusal{}
	}
	then := fmt.Sprintf("; a job that has waited %s starts there anyway", fmtWait(OverloadWait))
	if waitedOutOverload(j, now) {
		then = fmt.Sprintf("; it takes one waiting job every %s", fmtWait(OverloadWait))
	}
	return Refusal{State: OverloadedState + " (" + why + ")" + then, Busy: true}
}

// OverloadedState starts the refusal of an overloaded machine.
const OverloadedState = "overloaded by other work"

// othersFillCPU says whether what isn't Takt's leaves m's CPU no room for a
// job, whatever Takt's jobs there do.
func othersFillCPU(m model.Machine) bool {
	if m.CPUPSIMeasured || m.Cores <= 0 {
		return false
	}
	jobs := 0.0
	for _, cores := range m.JobsCPUCores {
		jobs += cores
	}
	return m.CPUUsePct-100*jobs/float64(m.Cores) >= maxCPUUsePct(m)
}

// slowedBy ranks m by how much other work slows a job there down: 0 when it
// doesn't, and more the less of a processor the job would get.
func slowedBy(m model.Machine, now time.Time) int {
	why, share := Overloaded(m, now)
	if why == "" {
		return 0
	}
	return 101 - min(share, 100)
}
