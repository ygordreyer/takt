package model

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Caller is who asks about the fleet: an agent session or a person at a
// terminal. Status lists its own jobs first, and the rest without their
// command lines.
type Caller struct {
	// Dir is the checkout it works in (its git top level when it has one):
	// a job from Dir or a directory in it is its own.
	Dir string
	// Submitter is what its jobs carry as Submitter: "" over the
	// coordinator's socket, its machine's name over the network.
	Submitter string
	// Session is TAKT_SESSION when set: a job whose RequestedBy names it is
	// its own, from whichever directory.
	Session string
}

// Owns says whether j is the caller's own job: from its machine and its
// directory, or from its session.
func (c Caller) Owns(j Job) bool {
	if j.Submitter != c.Submitter {
		return false
	}
	if c.Session != "" && strings.HasSuffix(j.RequestedBy, "("+c.Session+")") {
		return true
	}
	if c.Dir == "" || j.WorkDir == "" {
		return false
	}
	rel, err := filepath.Rel(c.Dir, j.WorkDir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Mine are the caller's jobs in st, running and queued ones first, then
// those that ended, newest first within each.
func (c Caller) Mine(st StatusSummary) []Job {
	// A job on its way from the queue to a machine can be in two lists at
	// once: list it once, as the first list has it.
	seen := map[string]bool{}
	var live, ended []Job
	for _, list := range [][]Job{st.Running, st.Queued, st.Recent} {
		for _, j := range list {
			if !c.Owns(j) || seen[j.ID] {
				continue
			}
			seen[j.ID] = true
			if j.State.Terminal() {
				ended = append(ended, j)
			} else {
				live = append(live, j)
			}
		}
	}
	newest := func(js []Job) {
		sort.SliceStable(js, func(a, b int) bool { return js[a].CreatedAt.After(js[b].CreatedAt) })
	}
	newest(live)
	newest(ended)
	return append(live, ended...)
}

// RequestedWithSession is who, with TAKT_SESSION (session) when set: what
// Caller.Owns looks for in RequestedBy.
func RequestedWithSession(who, session string) string {
	if session == "" {
		return who
	}
	return fmt.Sprintf("%s (%s)", who, session)
}

// JobLine is a job in one line: id, name, state, and where it runs, why it
// waits or how it ended. Another's job (own false) adds its project and
// never its command line, which is that person's business.
func JobLine(j Job, own bool, now time.Time) string {
	name := j.Kind
	if name == "" && own {
		name = j.Command
	}
	line := fmt.Sprintf("%s %q", j.ID, name)
	if !own && j.Project != "" {
		line += " (" + j.Project + ")"
	}
	line += " " + string(j.Shown())
	switch {
	case j.State == StateRunning:
		if w := j.Where(); w != "" {
			line += " on " + w
		}
		if !j.StartedAt.IsZero() {
			line += " for " + now.Sub(j.StartedAt).Round(time.Second).String()
		}
	case j.State == StateQueued:
		line += " " + j.Priority.String()
		if j.WaitReason != "" {
			line += ": " + j.WaitReason
		}
	case j.State.Terminal():
		line += fmt.Sprintf(" (exit %d)", j.ExitCode)
		if !j.EndedAt.IsZero() {
			line += " " + now.Sub(j.EndedAt).Round(time.Second).String() + " ago"
		}
	}
	return line
}

// Private is j as someone else sees it in a job's details: without its
// command line and environment.
func (j Job) Private() Job {
	j.Command = ""
	j.Env = nil
	j.PrepareCmd = ""
	return j
}
