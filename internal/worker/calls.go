package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/power"
)

// errArgs is what a call answers to arguments it can't take: the
// coordinator and the worker are the same build, so it is a bug.
var errArgs = errors.New("wrong arguments")

// Handler serves the coordinator's calls to the worker named name.
func Handler(name string) http.Handler {
	return link.Handler(Calls(name))
}

// Calls are what the coordinator asks of the worker named name over its
// link. They run in the worker's own process; a job's runner is the one
// thing started apart, so the job outlives a worker restart.
func Calls(name string) map[string]link.Command {
	start := func(in io.Reader, asks bool) error {
		var req ExecRequest
		if err := json.NewDecoder(in).Decode(&req); err != nil {
			return fmt.Errorf("the request: %w", err)
		}
		req.AsksToStart = asks
		// A Mac woken by network packet can stay in a dark wake, which
		// macOS ends by sleeping mid-job; starting a job makes it a full wake.
		_ = stayAwake()
		forgetGPUPeak(sanitizeUnit(req.JobID))
		return StartDetached(req)
	}
	calls := map[string]link.Command{
		// probe [fresh]: the machine as it is now; fresh reads its power
		// settings again instead of reusing a recent reading, and each
		// seat-lock:<seat>=<folder> asks whether that lock can be taken.
		"probe": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			m := Probe(name, slices.Contains(args, "fresh"))
			m.SeatLocked = seatLocksNow(args)
			noteWorkDisk(m.WorkDisk)
			m.CPUCheck = cpuCheckNow(m)
			m.Readiness = append(m.Readiness, cpuNotes(m)...)
			return m, nil
		},
		// start: run the ExecRequest on stdin, detached from the worker.
		"start": func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
			return nil, start(in, false)
		},
		// start-asking: the same, but its command waits for permit. A call
		// of its own, so a worker that can't wait never gets such a start.
		"start-asking": func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
			return nil, start(in, true)
		},
		// start-state <job> <attempt> <phase>: how far the attempt's start is,
		// answered once it is no longer at phase, or after a while.
		"start-state": func(ctx context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 3 {
				return nil, errArgs
			}
			attempt, err := strconv.Atoi(args[1])
			if err != nil {
				return nil, errArgs
			}
			return startPhase(ctx, args[0], attempt, args[2]), nil
		},
		// permit <job> <attempt>: the attempt's command may start.
		"permit": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			attempt, err := strconv.Atoi(args[1])
			if err != nil {
				return nil, errArgs
			}
			return nil, permitStart(args[0], attempt)
		},
		// tools <name>...: which of these programs a job here would find.
		"tools": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			return askTools(args), nil
		},
		// attach <job> <attempt> <offset>: stream the attempt's log from
		// offset until it ends, and answer its result.
		"attach": func(ctx context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
			if len(args) != 3 {
				return nil, errArgs
			}
			attempt, _ := strconv.Atoi(args[1])
			offset, _ := strconv.ParseInt(args[2], 10, 64)
			res, ok := Attach(ctx, args[0], attempt, offset, out)
			if !ok {
				return nil, errors.New("attach interrupted")
			}
			res.PeakGPUMemMB = max(res.PeakGPUMemMB, gpuPeakMB(sanitizeUnit(args[0])))
			return res, nil
		},
		// ports <job> <attempt>: the ports the attempt listens on.
		"ports": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			attempt, _ := strconv.Atoi(args[1])
			return jobPorts(args[0], attempt)
		},
		// forward <job> <attempt> <port> <name> <new|resume>: carry the
		// submitter's connection of that name to the attempt's port.
		"forward": func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			if len(args) != 5 || args[3] == "" {
				return nil, errArgs
			}
			attempt, _ := strconv.Atoi(args[1])
			port, _ := strconv.Atoi(args[2])
			return nil, forwards.Serve(ctx, AttemptKey(args[0], attempt), args[3], args[4] == "resume", func(ctx context.Context) (net.Conn, error) {
				return dialJobPort(ctx, args[0], attempt, port)
			}, in, out)
		},
		"stop": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 {
				return nil, errArgs
			}
			err := Stop(args[0])
			return stopResult(args[0]), err
		},
		// revoke <job> <attempt>: take back an attempt's launch permission,
		// or say it was used.
		"revoke": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			attempt, err := strconv.Atoi(args[1])
			if err != nil {
				return nil, errArgs
			}
			return Revoke(args[0], attempt)
		},
		// gone <job> <attempt>: whether nothing of an attempt that is over
		// is left; what is left is stopped.
		"gone": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			attempt, err := strconv.Atoi(args[1])
			if err != nil {
				return nil, errArgs
			}
			return AttemptGone(args[0], attempt)
		},
		// reap: stop job processes the coordinator no longer runs.
		"reap": func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
			var req ReapRequest
			if err := json.NewDecoder(in).Decode(&req); err != nil {
				return nil, fmt.Errorf("the request: %w", err)
			}
			keep := map[string]bool{}
			for _, k := range req.Keep {
				keep[k] = true
			}
			grace := time.Duration(req.GraceSec) * time.Second
			res := Reap(keep, grace, req.Owner)
			if req.Running != nil {
				letGoAllBut(req.Running, grace, req.Owner)
			}
			return res, nil
		},
		// let-go <job> <attempt>: the coordinator has what it wants of the
		// attempt, so what it left may go when the disk is short.
		"let-go": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			attempt, err := strconv.Atoi(args[1])
			if err != nil {
				return nil, errArgs
			}
			return nil, LetGo(args[0], attempt)
		},
		// receive-bundle <repo>: fetch the snapshot bundle on stdin.
		"receive-bundle": func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 {
				return nil, errArgs
			}
			return nil, receiveBundle(args[0], in)
		},
		// mirror-haves <repo>: the newest snapshots the mirror of repo has,
		// so the coordinator sends only what is new.
		"mirror-haves": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 || !gitship.ValidRepoID.MatchString(args[0]) {
				return nil, errArgs
			}
			haves := gitship.Haves(gitship.MirrorDir("", args[0]), 64)
			if haves == nil {
				haves = []string{}
			}
			return haves, nil
		},
		// receive-snapshot <repo> <ref>=<sha>...: fetch the bundle on stdin,
		// if any, into the mirror of repo, then point each ref at its
		// commit: refs whose commits the mirror had already aren't in the
		// bundle.
		"receive-snapshot": func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			if len(args) < 2 {
				return nil, errArgs
			}
			return nil, receiveSnapshot(args[0], args[1:], in)
		},
		// collect-artifacts <repo> <job> <work-dir> <pattern>...: a gzipped
		// tar of the matching files.
		"collect-artifacts": func(_ context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
			if len(args) < 4 {
				return nil, errArgs
			}
			return nil, collectArtifacts(args[0], args[1], args[2], args[3:], out)
		},
		"fetch-canary": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 {
				return nil, errArgs
			}
			return nil, FetchCanary(args[0])
		},
		"sleep": func(context.Context, []string, io.Reader, io.Writer) (any, error) {
			return nil, sleepSoon()
		},
		// send-wake <mac> <broadcast>: wake a machine on this one's network.
		"send-wake": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			if len(args) != 2 {
				return nil, errArgs
			}
			return nil, power.Wake(args[0], args[1], "255.255.255.255")
		},
		"stay-awake": func(context.Context, []string, io.Reader, io.Writer) (any, error) {
			return nil, stayAwake()
		},
		// capabilities key=on|off...: what the machine runs besides
		// containers; answers what it applied, a line each.
		"capabilities": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			return applyCapabilityArgs(args)
		},
		// interactive on|off: optional memory to keep in MB on stdin.
		"interactive": func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
			if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
				return nil, errArgs
			}
			var keepMB int
			if in != nil {
				err := json.NewDecoder(io.LimitReader(in, 64)).Decode(&keepMB)
				if err != nil && !errors.Is(err, io.EOF) || keepMB < 0 {
					return nil, errArgs
				}
			}
			return ApplyInteractive(args[0] == "on", keepMB), nil
		},
		// windows-vm start (the spec on stdin, its log streamed) or
		// windows-vm stop <job> <attempt>.
		"windows-vm": func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			switch {
			case len(args) == 1 && args[0] == "start":
				// A VM that didn't start says why in its answer, not as
				// the call's error, which means the link failed.
				var spec WinVMStart
				if err := json.NewDecoder(in).Decode(&spec); err != nil {
					return WinVMStarted{Err: "the spec: " + err.Error()}, nil
				}
				ctx, cancel := context.WithTimeout(ctx, 5*time.Minute+WinSetupBudget(spec))
				defer cancel()
				started, err := StartWindowsVM(ctx, spec, out)
				if err != nil {
					started.Err = err.Error()
					var se *WinSetupError
					if errors.As(err, &se) {
						started.SetupFailed, started.SetupCached = true, se.Cached
					}
				}
				return started, nil
			case len(args) == 3 && args[0] == "stop":
				attempt, _ := strconv.Atoi(args[2])
				StopWindowsVM(args[1], attempt)
				return nil, nil
			}
			return nil, errArgs
		},
		"windows-image-retry": func(context.Context, []string, io.Reader, io.Writer) (any, error) {
			return nil, RetryWindowsImage()
		},
		// accept-labels <label>...: take only jobs with these labels; none
		// takes every job.
		"accept-labels": func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			return nil, setAcceptLabels(args)
		},
	}
	checkLabels(calls)
	return calls
}

// ReapRequest is what the coordinator sends to reap: the attempts to leave
// alone ("<job>-r<attempt>"), those of them it still runs (nil when it can't
// say), the age under which attempts are spared, and the coordinator's id.
type ReapRequest struct {
	Keep     []string `json:"keep"`
	Running  []string `json:"running"`
	GraceSec int      `json:"grace_sec"`
	Owner    string   `json:"owner"`
}
