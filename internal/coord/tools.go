package coord

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/program"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// A job that would only end with "command not found" doesn't start. Its
// worker looks its program up first (worker/permission.go), and the job
// goes to a machine that has it. --feature tool:NAME asks beforehand, for a
// program that a script calls. Workers answer only yes or no, for the names
// asked.

const (
	submitToolsWait = 5 * time.Second
	toolsAskAgain   = 10 * time.Second
)

// toolNames are the programs j asks for by name.
func toolNames(j model.Job) []string {
	var names []string
	for _, f := range j.Needs.Features {
		if name, ok := program.ToolName(f); ok && name != "" {
			names = append(names, name)
		}
	}
	return names
}

// askForSubmit asks what j's placement turns on: the programs it names, and
// the one its command begins with where a machine was known to lack it.
func (c *Coordinator) askForSubmit(machines []model.Machine, j model.Job) []model.Machine {
	names := toolNames(j)
	for _, m := range machines {
		first := j.Program(m.OS == "windows")
		if has, asked := m.Tools[first]; asked && !has && !slices.Contains(names, first) {
			names = append(names, first)
		}
	}
	return c.askTools(machines, names, true, submitToolsWait)
}

// checkTools refuses a tool feature that can't be answered.
func checkTools(j model.Job) error {
	for _, f := range j.Needs.Features {
		name, ok := program.ToolName(f)
		switch {
		case !ok:
		case name == "":
			return fmt.Errorf("feature %q: give a program's name, like tool:ffmpeg", f)
		case j.Container != nil:
			return fmt.Errorf("feature %s asks for a program of the machine itself, and this job runs in its project's image: put %s in the image", f, name)
		}
	}
	return nil
}

// unasked are the names m hasn't answered yet; with again, or said no to:
// somebody may have just installed it.
func unasked(m model.Machine, names []string, again bool) []string {
	if !m.Online || !m.AsksToStart || m.EphemeralJob != "" {
		return nil
	}
	var out []string
	for _, n := range names {
		if has, asked := m.Tools[n]; !asked || again && !has {
			out = append(out, n)
		}
	}
	return out
}

// askTools asks the machines about names they haven't answered yet, and
// returns machines with the answers that came within wait.
func (c *Coordinator) askTools(machines []model.Machine, names []string, again bool, wait time.Duration) []model.Machine {
	machines = slices.Clone(machines)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var wg sync.WaitGroup
	for i, m := range machines {
		ask := unasked(m, names, again)
		if len(ask) == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if found, err := c.toolsOf(ctx, m, ask); err == nil {
				machines[i].Tools = c.noteTools(m.Name, found)
			}
		}()
	}
	wg.Wait()
	return machines
}

func (c *Coordinator) toolsOf(ctx context.Context, m model.Machine, names []string) (map[string]bool, error) {
	if c.toolsFn != nil {
		return c.toolsFn(m, names)
	}
	return c.remoteFor(m).Tools(ctx, names)
}

// noteTools records a machine's answers until its next probe, which has
// them too.
func (c *Coordinator) noteTools(machine string, found map[string]bool) map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noteToolsLocked(machine, found)
}

func (c *Coordinator) noteToolsLocked(machine string, found map[string]bool) map[string]bool {
	m, ok, _ := c.store.GetMachine(machine)
	if !ok {
		return found
	}
	all := maps.Clone(m.Tools)
	if all == nil {
		all = map[string]bool{}
	}
	maps.Copy(all, found)
	m.Tools = all
	_ = c.store.UpsertMachine(m)
	return all
}

// askToolsForLocked asks for queued jobs what a machine that joined, woke
// up or restarted hasn't said yet.
func (c *Coordinator) askToolsForLocked(machines []model.Machine, queued []model.Job) {
	var names []string
	for _, j := range queued {
		names = append(names, toolNames(j)...)
		for _, miss := range j.Missing {
			// So it shows soon that somebody installed it.
			if name, _ := program.ToolName(program.ToolFeature + miss.Program); name != "" {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for _, m := range machines {
		if len(unasked(m, names, false)) == 0 || time.Since(c.toolsAsked[m.Name]) < toolsAskAgain {
			continue
		}
		c.toolsAsked[m.Name] = time.Now()
		go func() {
			c.askTools([]model.Machine{m}, names, false, submitToolsWait)
			c.triggerTick()
		}()
	}
}

// programMissing sends a job whose program m lacks back to the queue.
func (c *Coordinator) programMissing(j model.Job, m model.Machine, res worker.ExecResult, logFile io.Writer) {
	host := c.hostOf(m)
	// Machines are asked about plain names only.
	name, _ := program.ToolName(program.ToolFeature + res.MissingProgram)
	why := fmt.Sprintf("%s isn't on %s, so the job didn't start there", res.MissingProgram, host.Name)
	c.turnedDown(j, m, why, logFile, func(cur *model.Job) {
		missing := maps.Clone(cur.Missing)
		if missing == nil {
			missing = map[string]model.MissingProgram{}
		}
		missing[host.Name] = model.MissingProgram{Program: res.MissingProgram, At: time.Now(), OwnPath: res.ToolHere}
		cur.Missing = missing
		if !res.ToolHere && name != "" {
			c.noteToolsLocked(host.Name, map[string]bool{name: false})
		}
	})
	if name != "" {
		go func() { // its probes report the names it was asked
			ctx, cancel := context.WithTimeout(context.Background(), submitToolsWait)
			defer cancel()
			if found, err := c.toolsOf(ctx, host, []string{name}); err == nil {
				c.noteTools(host.Name, found)
			}
		}()
	}
}

// unanswered names the machines that never said whether they have the
// programs j asks for.
func unanswered(machines []model.Machine, j model.Job) string {
	var who []string
	for _, m := range machines {
		if m.EphemeralJob == "" && slices.ContainsFunc(toolNames(j), func(n string) bool { _, asked := m.Tools[n]; return !asked }) {
			who = append(who, m.Name)
		}
	}
	if len(who) == 0 {
		return ""
	}
	return " (no answer from " + joinAnd(who) + ": offline, or an older Takt)"
}

// programNowhere says why no machine is left for a queued job whose program
// was looked for: every one that could run it lacks it.
func programNowhere(machines []model.Machine, j model.Job, history map[string]model.HistoryStats, now time.Time) string {
	if j.Here || j.Container != nil {
		return ""
	}
	for _, miss := range j.Missing {
		if strings.HasPrefix(miss.Program, ".") || program.IsPath(miss.Program) && !strings.HasPrefix(miss.Program, "/") && !strings.HasPrefix(miss.Program, `\\`) && !strings.Contains(miss.Program, ":") {
			return miss.Program + " isn't among the files that came with this job, so nothing was started. A file that git ignores stays behind"
		}
	}
	lacks := func(m model.Machine) string { return m.LacksProgram(j, sched.VMKind(m, j) == "", now) }
	if !slices.ContainsFunc(machines, func(m model.Machine) bool { return lacks(m) != "" }) {
		return ""
	}
	name, looked := "", []string(nil)
	bare := j
	bare.Missing, bare.TriedAt = nil, time.Time{}
	n := sched.EffectiveNeeds(j, history)
	for _, m := range machines {
		lacking := lacks(m)
		if m.Asleep() && !m.WontWake() {
			m.Online, m.AsleepSince = true, time.Time{}
		}
		if lacking != "" {
			m.Tools = maps.Clone(m.Tools)
			delete(m.Tools, lacking)
		}
		if !sched.MachineFitsStatic(m, bare, n, now) {
			continue
		}
		if lacking == "" {
			return ""
		}
		name, looked = lacking, append(looked, m.Name)
	}
	if name == "" {
		return ""
	}
	return fmt.Sprintf("no machine that can run this job has %s (looked on %s), so nothing was started", name, joinAnd(looked))
}
