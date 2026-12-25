package coord

import (
	"slices"

	"takt.now/takt/internal/hook"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// The held memory policy's part in the coordinator (the rules are in
// sched/held.go): it gives each queued job the promise it would start
// with, and keeps the running ones'.

// nameHeld keeps the history of commands apart whose memory has nothing in
// common, under the held policy: python3 a.py from python3 b.py, a test
// run on one file from the whole suite. named says its submitter named the
// job, and that name stays.
func (c *Coordinator) nameHeld(j *model.Job, named bool) {
	if !c.memoryPolicy().held() {
		return
	}
	_, kind := hook.ClassifyMemory(j.Command, nil, nil)
	if kind == "" {
		return
	}
	if !named {
		j.Kind = kind
	}
	j.Family = kind
	for _, f := range slices.Compact(slices.Sorted(slices.Values(j.Needs.Features))) {
		j.Family += " +" + f
	}
}

// firstMemMB is what j is promised with no history to go by.
func (s MemorySettings) firstMemMB(j model.Job) int {
	switch class, _ := hook.ClassifyMemory(j.Command, s.LightFamilies, s.HeavyFamilies); class {
	case hook.MemLight:
		return s.LightMemMB
	case hook.MemHeavy:
		return s.HeavyMemMB
	}
	return s.UnknownMemMB
}

// promise gives each queued job its promise as history has it now, or
// takes it away where the policy isn't held.
func promise(s MemorySettings, queued []model.Job, history map[string]model.HistoryStats) {
	for i := range queued {
		queued[i].HoldMemMB, queued[i].GuessFloorMB = 0, 0
		if s.held() {
			sched.SetPromise(&queued[i], history, s.firstMemMB(queued[i]))
		}
	}
}

// promiseStepMB is the step a promise is raised by, so a job that grows
// slowly isn't saved at every sample.
const promiseStepMB = 256

// keepPromisesLocked raises the promise of each running job that uses more
// than it, for good, and gives one to a job started before the policy was
// held. Nothing lowers a promise. c.mu is held.
func (c *Coordinator) keepPromisesLocked(s MemorySettings, machines []model.Machine, running []model.Job, history map[string]model.HistoryStats) {
	useMB := map[string]int{}
	for _, m := range machines {
		for id, mb := range m.JobsMemMB {
			useMB[id] = mb
		}
	}
	for i := range running {
		j := &running[i]
		hold := j.HoldMemMB
		if hold <= 0 {
			if !s.held() || j.AttachedTo != "" {
				continue
			}
			hold = max(sched.EffectiveNeeds(*j, history).MemMB, j.ReservedMemMB)
		}
		if use := useMB[j.ID]; use > hold {
			hold = (use + promiseStepMB - 1) / promiseStepMB * promiseStepMB
		}
		if hold != j.HoldMemMB {
			j.HoldMemMB = hold
			_ = c.store.SaveJob(*j) // what it uses raises it again if this is lost
		}
	}
}
