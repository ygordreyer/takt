package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/sched"
)

func runStatus(stateDir string, args []string) {
	fs := newFlags("status")
	asJSON := defineJSONFlag(fs)
	parseFlags("status", fs, args)
	noArgs("status", fs.Args())

	client := coord.NewClient(stateDir)
	st, err := client.Status(context.Background())
	if err != nil {
		fatal(err)
	}
	// What a machine needed may be installed by now: have it look again,
	// as doctor does, so status doesn't say to install what is there.
	ctx, cancel := context.WithTimeout(context.Background(), statusRecheckWait)
	recheckSetup(ctx, client, &st)
	cancel()
	if *asJSON {
		for i := range st.Running {
			st.Running[i].State = st.Running[i].Shown()
		}
		printJSON(st)
		return
	}
	if st.CoordinatorVersion != "" && st.CoordinatorVersion != model.BuildVersion {
		restart := "systemctl --user restart takt.service"
		if _, ok := paths.SystemInstall(); ok {
			restart = "systemctl restart takt.service"
		}
		coord.SayVersionOnce(fmt.Sprintf("takt: the coordinator runs %s, this is %s; restart it with takt drain && %s", st.CoordinatorVersion, model.BuildVersion, restart))
	}
	cwd, _ := os.Getwd()
	writeStatus(os.Stdout, st, client.Caller(cwd), time.Now(), verbose)
}

// statusRecheckWait bounds how long takt status waits for machines that
// need setup to look again: past it, it shows what it has.
const statusRecheckWait = 5 * time.Second

// checkAgainer has a machine probed afresh; tests fake it.
type checkAgainer interface {
	CheckAgain(ctx context.Context, name string) (model.MachineStatus, error)
}

// recheckSetup has each online machine that says it needs setup (git or
// Docker missing, with a command to fix it) look again, all at once, and
// puts what they say now in st. A machine reads git and Docker again only
// every so often: status said "needs setup ... install git" for two
// minutes after git was installed, while doctor, which asks it to look
// again, said ready. Machines that need nothing aren't asked, so status
// stays quick.
func recheckSetup(ctx context.Context, c checkAgainer, st *model.StatusSummary) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := range st.Machines {
		m := st.Machines[i]
		if !m.Online || !needsFix(m.Readiness) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ms, err := c.CheckAgain(ctx, m.Name); err == nil {
				mu.Lock()
				st.Machines[i] = ms
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

// needsFix says whether items hold something blocking that a person
// fixes (not a download that comes by itself).
func needsFix(items []model.ReadyItem) bool {
	for _, r := range items {
		if r.Blocking && r.Fix != "" {
			return true
		}
	}
	return false
}

// printJSON prints v as indented JSON on stdout.
func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// statusOwnEnded is how many of the caller's ended jobs takt status lists.
const statusOwnEnded = 5

// statusQueueShown is how many of other people's queued jobs takt status
// lists without -v.
const statusQueueShown = 10

// writeStatus is takt status: the caller's own jobs first (running,
// queued, and the last that ended), then the machines, then everyone
// else's queue by name and project, never their command lines. verbose
// adds full reasons, every queued job and the fleet's statistics.
func writeStatus(w io.Writer, st model.StatusSummary, caller model.Caller, now time.Time, verbose bool) {
	writeOwnJobs(w, st, caller, now, verbose)
	writeMachines(w, st, verbose)
	writeQueue(w, st, caller, verbose)
	if verbose {
		fmt.Fprintf(w, "\nCoordinator %s, this takt %s\n", st.CoordinatorVersion, model.BuildVersion)
		fmt.Fprintf(w, "Submit to result (24h): median %.1fs, p90 %.1fs\n", st.MedianSubmitSec, st.P90SubmitSec)
		fmt.Fprintf(w, "Identical runs shared (24h): %d\n", st.DedupeHits)
		if len(st.WasteHours) > 0 {
			keys := make([]string, 0, len(st.WasteHours))
			for k := range st.WasteHours {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			fmt.Fprint(w, "Wasted machine-hours (24h):")
			for _, k := range keys {
				fmt.Fprintf(w, " %s %.2fh", k, st.WasteHours[k])
			}
			fmt.Fprintln(w)
		}
	}
}

func writeOwnJobs(w io.Writer, st model.StatusSummary, caller model.Caller, now time.Time, verbose bool) {
	from := ""
	if caller.Dir != "" {
		from = " (" + filepath.Base(caller.Dir) + ")"
		if verbose {
			from = " (from " + caller.Dir + ")"
		}
	}
	mine := caller.Mine(st)
	if len(mine) == 0 {
		fmt.Fprintf(w, "Your jobs%s: none running, queued or recent\n", from)
		return
	}
	fmt.Fprintf(w, "Your jobs%s, newest first. takt wait ID waits for one.\n", from)
	var t table
	ended := 0
	for _, j := range mine {
		if j.State.Terminal() {
			if ended == statusOwnEnded {
				break
			}
			ended++
		}
		name := j.Kind
		if name == "" {
			name = j.Command
		}
		t.add(j.ID, string(j.Shown()), clip(name, 32), ownJobDetail(j, now, verbose))
	}
	t.write(w, "  ")
}

// ownJobDetail is the end of a job's row: where it runs and for how long,
// why it waits, or how it ended.
func ownJobDetail(j model.Job, now time.Time, verbose bool) string {
	switch {
	case j.State == model.StateRunning:
		d := "on " + j.Where()
		if !j.StartedAt.IsZero() {
			d += " for " + now.Sub(j.StartedAt).Round(time.Second).String()
		}
		return d
	case j.State == model.StateQueued:
		return j.Priority.String() + "  " + waitWords(j.WaitReason, verbose)
	case j.State.Terminal():
		d := fmt.Sprintf("exit %d", j.ExitCode)
		if j.State != model.StateDone && j.Reason != "" && j.Reason != d {
			d = j.Reason
			if !verbose {
				d = clip(shortReason(d), 60)
			}
		}
		if !j.EndedAt.IsZero() {
			d += ", " + now.Sub(j.EndedAt).Round(time.Second).String() + " ago"
		}
		return d
	}
	return ""
}

func writeMachines(w io.Writer, st model.StatusSummary, verbose bool) {
	fmt.Fprintf(w, "\nMachines (%d)\n", len(st.Machines))
	var t table
	head := []string{"NAME", "STATE", "CPU", "MEMORY", "JOBS"}
	if verbose {
		head = append(head, "FREE NOW", "OS")
	}
	t.add(head...)
	overbooked := false
	for _, m := range st.Machines {
		state := machineStateLine(m.Machine)
		row := []string{displayMachineName(m.Machine), state}
		if m.Online {
			cpu := fmt.Sprintf("%d of %d", m.ReservedCores, m.Cores)
			if m.ReservedCores > m.Cores {
				cpu += " *"
				overbooked = true
			}
			row = append(row, cpu, gbOf(m.ReservedMemMB, m.MemTotalMB), fmt.Sprint(m.RunningJobs))
			if verbose {
				row = append(row, gb(m.MemAvailMB), m.OS+"/"+m.Arch)
			}
		}
		t.add(row...)
		for _, r := range m.Readiness {
			mark := "!"
			if r.Info {
				mark = "·"
			}
			text := r.What + ": " + r.Detail
			switch {
			case verbose && r.Fix != "":
				text += " (fix: " + r.Fix + ")"
			case r.Fix != "":
				text = r.What + ": " + r.Fix
			default:
				text = clip(text, 100)
			}
			t.note("    " + mark + " " + text)
		}
	}
	t.write(w, "  ")
	if st.CoordinatorGitFix != "" {
		fmt.Fprintln(w, "  ! The coordinator has no git, so no job from a project starts: "+st.CoordinatorGitFix)
	}
	if overbooked {
		fmt.Fprintln(w, "  * More cores booked than the machine has: cores are a share, not a cap.")
	}
}

func writeQueue(w io.Writer, st model.StatusSummary, caller model.Caller, verbose bool) {
	var others []model.Job
	for _, q := range st.Queued {
		if !caller.Owns(q) {
			others = append(others, q)
		}
	}
	draining := ""
	if st.Draining {
		draining = " (draining: no new job starts until Takt restarts)"
	}
	fmt.Fprintf(w, "\nQueue: %d running, %d waiting%s\n", len(st.Running), len(st.Queued)+len(st.Uploads), draining)
	var t table
	// A job whose files are still arriving has no ID yet, whoever sent it.
	for _, u := range st.Uploads {
		row := []string{u.Priority.String(), clip(u.Name, 32), u.Project}
		if verbose {
			row = append([]string{"(uploading)"}, append(row, "")...)
			t.add(append(row, model.UploadReason(u))...)
			continue
		}
		t.add(append(row, u.Progress())...)
	}
	for i, q := range others {
		if !verbose && i == statusQueueShown {
			break
		}
		row := []string{q.Priority.String(), clip(q.Kind, 32), q.Project}
		if verbose {
			size := "auto-sized"
			cores, mem := q.Needs.Cores, q.Needs.MemMB
			if q.ReservedMemMB > 0 {
				cores, mem = q.ReservedCores, q.ReservedMemMB
			}
			if cores > 0 || mem > 0 {
				size = fmt.Sprintf("%d cores, %s", cores, gb(mem))
			}
			row = append([]string{q.ID}, append(row, size)...)
		}
		t.add(append(row, waitWords(q.WaitReason, verbose))...)
	}
	t.write(w, "  ")
	if more := len(others) - statusQueueShown; !verbose && more > 0 {
		fmt.Fprintf(w, "  and %d more: takt status -v lists them all\n", more)
	}
	var here []model.Job
	for _, r := range st.Running {
		if r.Here && !caller.Owns(r) {
			here = append(here, r)
		}
	}
	// A --here job runs on the machine that started it, which needn't be
	// the one asking (a worker sees the coordinator's): each row names it.
	if len(here) > 0 {
		fmt.Fprintf(w, "\nRunning with --here, each in its own checkout on the machine that started it (%d)\n", len(here))
		var h table
		for _, j := range here {
			h.add(j.ID, clip(j.Kind, 32), j.Project, "on "+j.Machine)
		}
		h.write(w, "  ")
	}
}

// waitWords is why a queued job waits: a few words, or with verbose, the
// coordinator's whole reason.
func waitWords(reason string, verbose bool) string {
	if reason == "" {
		return "waiting"
	}
	if verbose {
		return reason
	}
	if locked := seatLockReason(reason); locked != "" {
		return clip(locked, 200)
	}
	return clip(shortReason(reason), 60)
}

// seatLockReason is what a reason says of the machines where somebody has a
// seat's lock, and who: often nobody but them can end the wait.
func seatLockReason(r string) string {
	parts := strings.Split(r, " · ")
	return strings.Join(slices.DeleteFunc(parts, func(p string) bool { return !strings.Contains(p, sched.SeatLockedState) }), " · ")
}

// shortReason is the head of a reason: the words before its first
// parenthesis or semicolon ("waking build-box (no awake machine has room)"
// is "waking build-box").
func shortReason(r string) string {
	for _, sep := range []string{" (", "; "} {
		if i := strings.Index(r, sep); i > 0 {
			r = r[:i]
		}
	}
	return r
}

// clip cuts s to n characters, ending it with … when it cut.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:n-1]), " ") + "…"
}

// gb is mb in gigabytes, with one decimal under 10 GB.
func gb(mb int) string {
	return gbNumber(mb) + " GB"
}

// gbOf is "used of total GB".
func gbOf(used, total int) string {
	return gbNumber(used) + " of " + gb(total)
}

func gbNumber(mb int) string {
	g := float64(mb) / 1024
	if g < 10 && g != float64(int(g)) {
		return fmt.Sprintf("%.1f", g)
	}
	return fmt.Sprintf("%.0f", g)
}

// table lines up rows of cells, with notes printed under the row before
// them.
type table struct {
	rows []tableRow
}

type tableRow struct {
	cells []string
	note  string // a line of its own, unaligned
}

func (t *table) add(cells ...string) { t.rows = append(t.rows, tableRow{cells: cells}) }

func (t *table) note(line string) { t.rows = append(t.rows, tableRow{note: line}) }

func (t *table) write(w io.Writer, indent string) {
	var widths []int
	for _, r := range t.rows {
		for i, c := range r.cells {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	for _, r := range t.rows {
		if r.cells == nil {
			fmt.Fprintln(w, r.note)
			continue
		}
		var b strings.Builder
		b.WriteString(indent)
		for i, c := range r.cells {
			b.WriteString(c)
			if i < len(r.cells)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c)+2))
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}
