package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"takt.now/takt/internal/program"
)

// An attempt started with start-asking runs nothing of the project before
// the coordinator says so. Its runner notes when its files are ready, and
// the last step before the command, already in the job's own process and at
// its priority, asks and waits. So a machine with no processor time to give
// never gets to ask, and the coordinator, which decides alone, can give the
// job to another one without an answer from this one: it never permits an
// attempt it took back. The launch marker (launch.go) stays the last word
// here, for a permission that was given and not used.
//
// Each step is a file in the attempt's runtime directory.
const (
	readyFile  = "ready"  // the job's files are in place
	askFile    = "ask"    // its command is next
	permitFile = "permit" // the coordinator lets it start
)

// How far an attempt's start is, as start-state answers.
const (
	StartSent    = ""        // no runner took charge yet
	StartTaken   = "taken"   // a runner gets its files
	StartReady   = "ready"   // its files are in place
	StartAsking  = "asking"  // its command is next, and waits for permit
	StartStarted = "started" // it may have run
	StartVoid    = "void"    // it never will
	StartEnded   = "ended"   // the attempt has a result
)

var (
	// startPoll is how often a waiting start looks for its permission.
	startPoll = 20 * time.Millisecond
	// startPhaseHold bounds how long one start-state call waits.
	startPhaseHold = 20 * time.Second
	// startWaitMax is how long a start waits for a coordinator that may
	// never come back. It gives up for good, so whoever comes back can run
	// the job again.
	startWaitMax = 10 * time.Minute
)

// launchGate is the runner's side of an attempt's permission.
type launchGate struct {
	dir    string
	asks   bool // for the coordinator's word too
	runner int  // its pid
	used   bool
}

// launch uses the attempt's permission, once per runner however many steps
// ask. Every runner calls it right before the first process the project
// controls, and runs nothing when it fails. A job run without a runner
// directory (takt run while no coordinator answers) has no gate.
func (req *ExecRequest) launch(ctx context.Context) error {
	g := req.gate
	if g == nil || g.used {
		return nil
	}
	if g.asks {
		if err := g.mark(readyFile); err != nil {
			return err
		}
		if err := g.await(ctx, nil); err != nil {
			return err
		}
	}
	if err := g.start(); err != nil {
		return err
	}
	g.used = true
	return nil
}

// mark notes a step.
func (g *launchGate) mark(name string) error {
	if err := createOnce(g.dir, name, ""); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("record the job's start: %w", err)
	}
	return nil
}

// start is the point of no return.
func (g *launchGate) start() error {
	err := createOnce(g.dir, launchFile, launchStarted)
	if errors.Is(err, os.ErrExist) {
		return errLaunchVoid
	}
	if err != nil {
		return fmt.Errorf("record the job's start: %w", err)
	}
	return nil
}

// await asks for the coordinator's permission and waits for it. orphaned
// says whether the runner is gone, whose job this then no longer is.
func (g *launchGate) await(ctx context.Context, orphaned func() bool) error {
	if err := g.mark(askFile); err != nil {
		return err
	}
	giveUp := time.Now().Add(startWaitMax)
	for {
		if started, voided := launchState(g.dir); started || voided {
			return errLaunchVoid
		}
		if orphaned != nil && orphaned() {
			return errLaunchVoid
		}
		if _, err := os.Stat(filepath.Join(g.dir, permitFile)); err == nil {
			return nil
		}
		if time.Now().After(giveUp) {
			_ = createOnce(g.dir, launchFile, launchVoided)
			return errLaunchVoid
		}
		select {
		case <-ctx.Done():
			return errors.New("timeout")
		case <-time.After(startPoll):
		}
	}
}

// permitStart lets a waiting attempt start.
func permitStart(jobID string, attempt int) error {
	err := createOnce(JobRuntimeDir(jobID, attempt), permitFile, "")
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

// StartPhase answers start-state.
type StartPhase struct {
	Phase string `json:"phase"`
}

// startPhase says how far an attempt's start is, once it left seen.
func startPhase(ctx context.Context, jobID string, attempt int, seen string) StartPhase {
	dir := JobRuntimeDir(jobID, attempt)
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	read := func() string {
		started, voided := launchState(dir)
		switch {
		case started:
			return StartStarted
		case voided:
			return StartVoid
		case has("result.json"):
			return StartEnded
		case has(askFile):
			return StartAsking
		case has(readyFile):
			return StartReady
		case has(runnerFile):
			return StartTaken
		}
		return StartSent
	}
	end := time.Now().Add(startPhaseHold)
	for {
		p := read()
		if p != seen || time.Now().After(end) {
			return StartPhase{Phase: p}
		}
		select {
		case <-ctx.Done():
			return StartPhase{Phase: p}
		case <-time.After(startPoll):
		}
	}
}

// missingProgram is the program the job's first command begins with, when
// it is certain that the job wouldn't find it in dir with env.
func (req *ExecRequest) missingProgram(dir string, env []string, windows bool) string {
	if req.gate == nil || !req.gate.asks || req.SnapshotRef == "" || len(req.wrapper) > 0 || req.sandboxHelper != "" {
		return "" // a wrapper or a sandbox may bring its own programs
	}
	command := req.Command
	if req.PrepareCmd != "" {
		command = req.PrepareCmd // it may bring the command's program
	}
	name := program.First(command, windows)
	if name == "" || !program.Missing(name, dir, env, windows) {
		return ""
	}
	return name
}

// withoutProgram ends an attempt whose program is missing here. It uses up
// the attempt first, so nothing of it can start any more.
func (req *ExecRequest) withoutProgram(name string, out io.Writer) ExecResult {
	if err := createOnce(req.gate.dir, launchFile, launchVoided); err != nil && !errors.Is(err, os.ErrExist) {
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	if out != nil {
		fmt.Fprintf(out, "takt: %s isn't on this machine, so the command wasn't started\n", name)
	}
	res := ExecResult{ExitCode: 1, InfraError: LaunchVoid + ": " + name + " isn't here", MissingProgram: name}
	if !program.IsPath(name) {
		res.ToolHere = askTools([]string{name})[name]
	}
	return res
}

// The programs the coordinator asked about, or a job missed. Every probe
// looks them up again, so what is installed or removed shows by itself.
// Only the names asked for are ever reported, and only whether they are here.
var tools struct {
	sync.Mutex
	names map[string]bool
}

// toolsMax bounds how many names a worker keeps.
const toolsMax = 200

func askTools(names []string) map[string]bool {
	tools.Lock()
	if tools.names == nil {
		tools.names = map[string]bool{}
	}
	for _, n := range names {
		if checked, _ := program.ToolName(program.ToolFeature + n); checked != "" && len(tools.names) < toolsMax {
			tools.names[n] = true
		}
	}
	tools.Unlock()
	return lookUp(names)
}

func toolsHere() map[string]bool {
	tools.Lock()
	names := make([]string, 0, len(tools.names))
	for n := range tools.names {
		names = append(names, n)
	}
	tools.Unlock()
	return lookUp(names)
}

func lookUp(names []string) map[string]bool {
	if len(names) == 0 {
		return nil
	}
	env := hostJobEnv()
	found := make(map[string]bool, len(names))
	for _, n := range names {
		if checked, _ := program.ToolName(program.ToolFeature + n); checked != "" {
			found[n] = !program.Missing(n, os.TempDir(), env, windowsHost)
		}
	}
	return found
}
