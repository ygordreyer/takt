package model

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// A job's rerun policy says what Takt may do when a run of it ends without
// a verdict: its machine failed, went to sleep or offline, or was needed
// for something else.
const (
	// RerunAlways: run it again from the start, here or elsewhere.
	RerunAlways = "always"
	// RerunBeforeStart: run it again only when it is proven that nothing of
	// the project ran yet (its image build and prepare count).
	RerunBeforeStart = "before-start"
	// RerunNever: one machine, one try.
	RerunNever = "never"
)

// RerunPolicies are the policies, as --rerun and takt.yml take them.
var RerunPolicies = []string{RerunAlways, RerunBeforeStart, RerunNever}

// ParseRerun checks a policy; "" leaves it to the fleet's default.
func ParseRerun(s string) (string, error) {
	if s == "" || slices.Contains(RerunPolicies, s) {
		return s, nil
	}
	return "", fmt.Errorf("rerun %q: use %s", s, strings.Join(RerunPolicies, ", "))
}

// ExitJobInterrupted is the exit code of a job that ended StateInterrupted.
const ExitJobInterrupted = 76

// Launch is the coordinator's record of the one launch permission of a job
// whose policy isn't always. It is on disk before the start is sent.
type Launch struct {
	Attempt int       `json:"attempt"`
	Machine string    `json:"machine"` // whose worker answers for it
	At      time.Time `json:"at"`
	// Acked: the worker answered that it took the start.
	Acked bool `json:"acked,omitempty"`
	// Void: the worker proved the attempt ran nothing, and never will.
	Void bool `json:"void,omitempty"`
	// NoProof: project code may have run where no worker keeps a record
	// (the setup of a project's Windows image).
	NoProof bool `json:"no_proof,omitempty"`
}

// RunsOnce says whether j's policy limits how often it may run.
func (j Job) RunsOnce() bool { return j.Rerun != "" && j.Rerun != RerunAlways }

// LaunchUsed says whether something of j may have run already, as far as
// the coordinator's own record tells.
func (j Job) LaunchUsed() bool {
	return j.Launch != nil && !j.Launch.Void
}
