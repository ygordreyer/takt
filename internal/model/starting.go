package model

import (
	"time"

	"takt.now/takt/internal/program"
)

// Permit is the coordinator's record of whether an attempt's command may
// start. It is made when the start is sent to a worker that asks, and
// decided once: Given lets it start, Refused takes the attempt back. It is
// on disk before anyone acts on it.
type Permit struct {
	Attempt int  `json:"attempt"`
	Given   bool `json:"given,omitempty"`
	Refused bool `json:"refused,omitempty"`
}

// Unpermitted says whether j's attempt was sent to a worker that waits for
// a permission it was never given: then nothing of it ran.
func (j Job) Unpermitted() bool {
	return j.Permit != nil && j.Permit.Attempt == j.Attempt() && !j.Permit.Given
}

// Shown is j's state as people and agents read it.
func (j Job) Shown() JobState {
	if j.State == StateRunning && j.Starting {
		return StateStarting
	}
	return j.State
}

// MissingProgram says that a job's program wasn't on a machine.
type MissingProgram struct {
	Program string    `json:"program"`
	At      time.Time `json:"at"`
	// OwnPath: the machine's other jobs find it, so it is this job's own
	// search path that lacks it.
	OwnPath bool `json:"own_path,omitempty"`
}

// MissingFor is how long a job keeps off a machine that lacked its program,
// unless the machine says it has it now.
const MissingFor = 15 * time.Minute

// ExitWillNotRun says that a job never started and never will, without
// anyone's help (cmd/takt's exitNeedsPerson).
const ExitWillNotRun = 75

// ExitNoProgram is the exit code of a job whose program no machine has.
// Nothing of it ran. 127 is a shell's own word for it.
const ExitNoProgram = 69

// Program is what the first command j runs on a machine begins with, when
// that is certain.
func (j Job) Program(windows bool) string {
	if j.PrepareCmd != "" {
		return program.First(j.PrepareCmd, windows)
	}
	return program.First(j.Command, windows)
}

// LacksProgram says which program of j's m is known to lack. native says
// whether j would run on m itself.
func (m Machine) LacksProgram(j Job, native bool, now time.Time) string {
	if miss, ok := j.Missing[m.Name]; ok && now.Sub(miss.At) < MissingFor && (miss.OwnPath || !m.Tools[miss.Program]) {
		return miss.Program
	}
	if !native || len(m.Tools) == 0 || j.Here || j.Container != nil {
		return ""
	}
	for _, kv := range j.Env {
		if len(kv) > 5 && (kv[:5] == "PATH=" || kv[:5] == "Path=") {
			return ""
		}
	}
	name := j.Program(m.OS == "windows")
	if has, asked := m.Tools[name]; asked && !has {
		return name
	}
	return ""
}
