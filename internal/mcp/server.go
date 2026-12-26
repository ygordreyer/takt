package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/protect"
)

const queueNeverVetoes = "Takt queues work across your machines; it never vetoes a task. Submit work and wait for the result rather than skipping verification."

type SubmitInput struct {
	Labels     []string `json:"labels,omitempty" jsonschema:"what the job is, such as work or personal: only machines that accept every label get anything of it"`
	Seats      []string `json:"seats,omitempty" jsonschema:"seats the job holds while it runs, as name or name=count (e.g. unity=1): things the fleet has a counted number of, such as a licence"`
	Rerun      string   `json:"rerun,omitempty" jsonschema:"when Takt may run it again after its machine failed or went away: always, before-start (only when nothing of it ran yet) or never; without it, the fleet's default"`
	Isolation  string   `json:"isolation,omitempty" jsonschema:"auto (default), isolated (project image or VM), native (trusted host), sandbox (MXC)"`
	Command    string   `json:"command,omitempty" jsonschema:"Shell command to execute (or give job instead)"`
	Job        string   `json:"job,omitempty" jsonschema:"A job named in the project's takt.yml (e.g. test), instead of command: runs its command with its needs, size, env and secrets; other arguments given here win"`
	WorkDir    string   `json:"work_dir,omitempty" jsonschema:"Working directory on the target machine"`
	Name       string   `json:"name,omitempty" jsonschema:"Job name for speed/RAM history and the dashboard (e.g. rails-unit, rails-system)"`
	Cores      int      `json:"cores,omitempty" jsonschema:"CPU cores needed; omit to size from history (1 for a new kind)"`
	MemMB      int      `json:"mem_mb,omitempty" jsonschema:"RAM needed in MB; omit to size from history (2048 for a new kind)"`
	GPUMemMB   int      `json:"gpu_mem_mb,omitempty" jsonschema:"GPU memory needed in MB; omit it and Takt goes by what the job's past runs used"`
	Features   []string `json:"features,omitempty" jsonschema:"What the job needs, never a machine: e.g. darwin (macOS), xcode or ios-simulator, arm64 or amd64, or the GPU capability the job uses: cuda, nvenc, vaapi, vulkan, opengl, rocm or metal (plain gpu means cuda), or tool:NAME for a machine that has the program NAME, like tool:ffmpeg. Leave empty by default: jobs go wherever there is room"`
	Here       bool     `json:"here,omitempty" jsonschema:"Run on this machine in the working directory as it is. Only for this machine's running services (a dev server you look at, the local database, a browser against the local app) or attached devices; never for tests or builds"`
	Priority   string   `json:"priority,omitempty" jsonschema:"Priority class: P0 (urgent/ship), P1 (check, default), P2 (explore), or P3 (idle)"`
	GroupID    string   `json:"group_id,omitempty" jsonschema:"Shared group ID for related jobs: when one fails, the others are cancelled"`
	NoCache    bool     `json:"no_cache,omitempty" jsonschema:"Run afresh: attach to no identical job already running, and run a project's Windows setup again even if it failed before"`
	TimeoutSec int      `json:"timeout_sec,omitempty" jsonschema:"Hard timeout in seconds"`
	Env        []string `json:"env,omitempty" jsonschema:"Plain environment variables (NAME or NAME=VALUE) to forward; secrets stay in [secrets]"`
	Artifacts  []string `json:"artifacts,omitempty" jsonschema:"Output artifact paths or globs to copy back to work_dir after completion"`
	With       []string `json:"with,omitempty" jsonschema:"Other local git repositories the job builds against (paths relative to work_dir, or absolute), uncommitted changes included: each is checked out beside the job's own where it sits relative to it here, so relative paths between them (a Cargo [patch] path) resolve"`
}

type WaitInput struct {
	JobID          string `json:"job_id,omitempty" jsonschema:"The job_id run returned. Left out, wait waits for this session's newest job and says which"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"How long to wait before answering that the job still runs (default 540, at most 1500); then call wait again"`
}

type LogsInput struct {
	JobID          string `json:"job_id" jsonschema:"Job ID"`
	Lines          int    `json:"lines,omitempty" jsonschema:"Number of trailing lines to return (default 100)"`
	Until          string `json:"until,omitempty" jsonschema:"a regular expression: wait until a line of the running job's log matches it (a ready line), then return that line"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"with until, how long to wait for the line (default 540, at most 1500)"`
}

type MachineInput struct {
	Machine string `json:"machine" jsonschema:"the machine's name, as takt status shows it"`
}

type CancelInput struct {
	JobID   string `json:"job_id,omitempty" jsonschema:"Job ID to cancel"`
	GroupID string `json:"group_id,omitempty" jsonschema:"Group ID to cancel all jobs in"`
}

type EmptyInput struct{}

type MachineSettingInput struct {
	Machine string `json:"machine" jsonschema:"the machine's name, as the capabilities tool lists it"`
	Setting string `json:"setting" jsonschema:"windows (Windows VMs), macos (macOS VMs) or linux_vm (the Linux VM container jobs run in on a Mac, or in WSL 2 on Windows)"`
	On      bool   `json:"on" jsonschema:"true turns it on, false turns it off"`
}

// ServeStdio runs the Takt MCP server over stdin/stdout.
// It runs for as long as the agent session that started it, often days,
// while updates install new takt builds: a submit goes through the takt
// installed then (see build.replaced), and every tool result says when the
// coordinator runs another version.
func ServeStdio(ctx context.Context, stateDir, key string) error {
	return serverForSession(coord.NewClient(stateDir), startedBuild(), key).Run(ctx, &mcp.StdioTransport{})
}

// sessionLabel names the agent session calling, for the coordinator's log
// of a setting it changed: its MCP client and TAKT_SESSION when set, else
// the directory it works in.
func sessionLabel(req *mcp.CallToolRequest) string {
	label := "an agent"
	if req != nil && req.Session != nil {
		if params := req.Session.InitializeParams(); params != nil && params.ClientInfo != nil && params.ClientInfo.Name != "" {
			label = params.ClientInfo.Name
		}
	}
	if s := os.Getenv("TAKT_SESSION"); s != "" {
		return label + ", " + s
	}
	if wd, err := os.Getwd(); err == nil {
		label += " in " + filepath.Base(wd)
	}
	return label
}

// newServer serves the tools through client; started is the takt executable
// the server runs from (nil when there is none to watch, as in tests).
func newServer(client *coord.Client, started *build) *mcp.Server {
	return serverForSession(client, started, os.Getenv("TAKT_SESSION"))
}
func serverForSession(client *coord.Client, started *build, key string) *mcp.Server {
	feed := &completionFeed{recent: []completion{}}
	var srv *mcp.Server
	srv = mcp.NewServer(&mcp.Implementation{
		Name:    "takt",
		Version: model.BuildVersion,
	}, feed.options(key, func(s *mcp.ServerSession, id string) { feed.watch(srv, s, client, id) }))
	srv.AddResource(&mcp.Resource{URI: completionURI, Name: "Completed Takt jobs", MIMEType: "application/json", Description: "Recent job IDs, states and exit codes for this session. Call wait for logs and artifacts."}, feed.read)
	srv.AddReceivingMiddleware(versionMiddleware(client))
	sess := &session{}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "run",
		Description: "Queue a command; Takt places it wherever there is room by what it needs, never on a named machine. Portable Git jobs use the project image or an offline MXC sandbox. macOS and Windows jobs use MXC or a VM. Outside Git, local execution requires here. Give job to run a job named in the project's takt.yml instead of a command. Leave features empty by default. Use here only for this machine's running services or attached devices. For special needs, check the capabilities tool first: a job no machine can ever run is refused with the reason. Returns a detached job_id immediately. Subscribe to takt://jobs/completions for updates and call wait with the job_id for the result, including after reconnecting. " + queueNeverVetoes,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in SubmitInput) (*mcp.CallToolResult, any, error) {
		requester := "MCP"
		if req != nil && req.Session != nil {
			if params := req.Session.InitializeParams(); params != nil && params.ClientInfo != nil && params.ClientInfo.Name != "" {
				requester = params.ClientInfo.Name
			}
		}
		requester = model.RequestedWithSession(requester, os.Getenv("TAKT_SESSION"))
		var j model.Job
		var notes []string
		var err error
		if exe, ok := started.replaced(); ok {
			// An update installed a new takt since this server started:
			// that build reads takt.yml and ships the project, not this one.
			j, notes, err = submitThrough(ctx, exe, in, requester)
			if errors.Is(err, errNoInstalledSubmit) {
				notes = append([]string{fmt.Sprintf("the takt installed at %s couldn't take this submit (%v), so this server's older build (%s) did", exe, err, model.BuildVersion)}, notes...)
				var more []string
				j, more, err = submitJob(ctx, client, in, requester)
				notes = append(notes, more...)
			}
		} else {
			j, notes, err = submitJob(ctx, client, in, requester)
		}
		if err != nil {
			res := &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
			return withNotes(res, notes), nil, nil
		}
		sess.ran(j.ID)
		feed.watch(srv, req.Session, client, j.ID)
		if j.State.Terminal() {
			return withNotes(jsonResult(finishedAnswer(ctx, client, j)), notes), nil, nil
		}
		return withNotes(jsonResult(pendingAnswer(ctx, client, j)), notes), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "wait",
		Description: "Wait for a job to finish and return its state, exit code, machine, execution environment, usage and the last lines of its log. Give the job_id run returned; without one it waits for this session's newest job. It waits up to timeout_seconds (default 540) and sends progress notifications meanwhile; a job still running then is answered with state running and its progress: call wait again. " + queueNeverVetoes,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in WaitInput) (*mcp.CallToolResult, any, error) {
		if in.JobID != "" {
			return waitForJob(ctx, client, req, in)
		}
		// No job_id: an agent whose client deferred the tool's schema
		// sends {}. Wait for its newest job, and say which.
		id, picked, err := newestJob(ctx, client, sess, caller(client))
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
		}
		in.JobID = id
		res, out, err := waitForJob(ctx, client, req, in)
		if res != nil {
			res.Content = append(res.Content, &mcp.TextContent{Text: "takt: no job_id given, so this waited for " + picked + ". Give job_id to wait for another."})
		}
		return res, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "protect",
		Description: "Protect the calling agent with a Linux systemd scope, macOS process tree memory watcher or Windows Job Object. Existing protection is reused.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ EmptyInput) (*mcp.CallToolResult, any, error) {
		res, err := protect.ProtectSelf(os.Getppid())
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "status",
		Description: "Show a short summary of the Takt fleet: your own jobs first (running, queued and recently ended ones from this session's checkout) with why each waits, one line per machine (state, free cores and memory, running jobs), the running and queued counts, and the first other jobs by name and project (limit sets how many). Give machine or job_id for the full details of one. To wait for a job, use wait, never status in a loop. A machine whose state is \"jobs off\" had Run jobs here turned off by a person: it runs nothing, and jobs only it can run wait; never use it again yourself unless asked. One whose state is \"draining\" was drained by a person: it finishes its running jobs and takes no new one; leave it so too. " + queueNeverVetoes,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in StatusInput) (*mcp.CallToolResult, any, error) {
		st, err := client.Status(ctx)
		if err != nil {
			return nil, nil, err
		}
		text := ""
		switch {
		case in.Machine != "":
			text, err = machineDetails(st, caller(client), in.Machine, time.Now())
		case in.JobID != "":
			text, err = jobDetails(st, caller(client), in.JobID)
		default:
			text = statusSummary(st, caller(client), in.Limit, time.Now())
			// The MCP server runs in the agent's session: when that session
			// is stalled at its own memory cap, say so first.
			if w := sessionWarning(); w != "" {
				text = w + "\n\n" + text
			}
		}
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "logs",
		Description: "Read the output log of a Takt job. To wait for a line in a running job's log (a server's ready line), give until, a regular expression: it returns the line as soon as one matches, or says the job ended first; never poll logs in a loop.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in LogsInput) (*mcp.CallToolResult, any, error) {
		if in.Until != "" {
			return logsUntil(ctx, client, req, in)
		}
		logs, err := client.Logs(ctx, in.JobID)
		if err != nil {
			return nil, nil, err
		}
		n := in.Lines
		if n <= 0 {
			n = 100
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: tailLines(logs, n)}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "cancel",
		Description: "Cancel a queued or running Takt job (or all jobs in a group_id).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CancelInput) (*mcp.CallToolResult, any, error) {
		if in.GroupID != "" {
			if err := client.CancelGroup(ctx, in.GroupID); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "cancelled group " + in.GroupID}},
			}, nil, nil
		}
		if err := client.Cancel(ctx, in.JobID); err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "cancelled job " + in.JobID}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "sleep",
		Description: "Put a Takt machine to sleep (only one that reports it can be woken over the network, and only when it runs no jobs). Takt wakes it again for queued work, or call wake.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in MachineInput) (*mcp.CallToolResult, any, error) {
		if err := client.Sleep(ctx, in.Machine); err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Machine + " is going to sleep"}}}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "wake",
		Description: "Wake a sleeping Takt machine with a magic packet and wait (up to 3 minutes) until its worker is back.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in MachineInput) (*mcp.CallToolResult, any, error) {
		took, err := client.Wake(ctx, in.Machine)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("%s is awake (%s)", in.Machine, took.Round(time.Second))}}}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "capabilities",
		Description: "What the fleet can run. Check it before submitting a job with special needs (darwin, xcode, windows, a GPU capability such as cuda, more cores or memory than usual). For each capability: available (machines that run it now; asleep ones Takt wakes), possible (machines that could after a change, with the reason and the command), unavailable (why no machine ever can), and the most cores, memory and GPU memory one job gets. " +
			"If a capability is unavailable, tell the user plainly that the fleet can't run that job and why; don't submit it. " +
			"For a route with setting, explain the download and get user approval before using machine_setting. " +
			"For other routes with ask_user (a machine with jobs off, draining, offline, waiting for login, or needing setup), only the person can change it: ask them, e.g. \"laptop could run this but has jobs off; can you turn them on?\" (takt machine set laptop --jobs on, or the dashboard's ⋯ menu → Run jobs here). Never use a machine again yourself.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ EmptyInput) (*mcp.CallToolResult, any, error) {
		caps, err := client.Capabilities(ctx)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(caps), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "machine_setting",
		Description: "Turn one of a machine's capability settings on or off: windows (run Windows jobs in VMs: an x86_64 machine, Linux with KVM or Windows with QEMU and the Hypervisor Platform; its first image takes about an hour and 25 GB), macos (run macOS jobs in VMs on a Mac, one Xcode image of about 71 GB) or linux_vm (run container jobs in a Linux VM: a Mac's Tart VM, or a WSL 2 distro of Takt's own on Windows, which needs WSL installed once by an administrator). " +
			"Change a setting only when the user asked you to. Explain the download first. Turning Windows VMs off deletes the image. " +
			"Whether a machine runs jobs at all, Interactive and auto-sleep are the person's settings and aren't changed here. The coordinator logs the change as from MCP and this session.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in MachineSettingInput) (*mcp.CallToolResult, any, error) {
		key := coord.SettingKey(in.Setting)
		if key == "" {
			return nil, nil, fmt.Errorf("no setting %q: windows, macos or linux_vm (running jobs at all, Interactive and auto-sleep are the person's)", in.Setting)
		}
		if err := client.SetCapabilityFromMCP(ctx, in.Machine, key, in.On, sessionLabel(req)); err != nil {
			return nil, nil, err
		}
		state := "off"
		if in.On {
			state = "on"
		}
		text := fmt.Sprintf("%s %s for %s", in.Setting, state, in.Machine)
		if in.On {
			text += "; the machine gets ready by itself (an image download or build), and jobs that need it wait for it"
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	})

	return srv
}

// caller is the agent session this server serves: its checkout (the
// directory it was started in) and TAKT_SESSION.
func caller(client *coord.Client) model.Caller {
	dir, _ := os.Getwd()
	return client.Caller(dir)
}

func jsonResult(v any) *mcp.CallToolResult {
	b, _ := json.MarshalIndent(v, "", "  ")
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
	}
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return s
	}
	return fmt.Sprintf("... (%d lines omitted)\n%s", len(lines)-n, strings.Join(lines[len(lines)-n:], "\n"))
}

// artifactsWait is how long a tool call asks again for a job's artifacts:
// its client gives up on a call that takes longer than waitMax.
const artifactsWait = 10 * time.Minute

// deliverArtifacts writes the artifacts the coordinator kept for j into its
// checkout, as the agent's user (a system install's service never writes
// into a home), and says where they landed.
func deliverArtifacts(ctx context.Context, client *coord.Client, j model.Job) []string {
	var written []string
	err := coord.AskAgain(ctx, artifactsWait, func() (err error) {
		written, err = client.DeliverArtifacts(ctx, j)
		return err
	}, func(error) {})
	var out []string
	for _, w := range written {
		out = append(out, "artifact written: "+filepath.Join(j.WorkDir, w))
	}
	if err != nil {
		out = append(out, "artifacts not written: "+err.Error())
	}
	return out
}
