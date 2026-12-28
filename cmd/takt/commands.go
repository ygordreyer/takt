package main

import (
	"flag"
	"fmt"
	"os"

	"takt.now/takt/internal/coord"
)

// The flags of each command, defined once: the command parses them, and
// its help and the CLI reference list them.

type runOptions struct {
	isolation, rerun, priority, mem, features, name, cwd, group, canary, fromHook, machine *string
	cores, gpuMem, timeout                                                                 *int
	here, noCache, detach, asJSON, quiet                                                   *bool
	artifacts, env, with, forward, labels, seats                                           stringListFlag
}

func defineRunFlags(fs *flag.FlagSet) *runOptions {
	o := &runOptions{}
	o.name = fs.String("name", "", "Name the job, for its history, sizing and the dashboard")
	o.mem = fs.String("mem", "", "Memory estimate such as 512M or 4G. Takt learns reservations from past runs and starts at 2G for a new name. The enforced limit can be higher")
	o.cores = fs.Int("cores", 0, "Cores to reserve: a share, not a cap. Learned from its past runs; 1 for a new name")
	o.gpuMem = fs.Int("gpu-mem", 0, "GPU memory it needs, in MB (without it: what its past runs used)")
	o.isolation = fs.String("isolation", "", "Execution policy: auto (default), isolated (project container or VM), native (trusted host), sandbox (MXC)")
	o.rerun = fs.String("rerun", "", "When Takt may run it again after its machine failed, slept or went away: always, before-start (only when nothing of it ran yet) or never. Without it, the fleet's default (takt fleet), which starts as always")
	fs.Var(&o.labels, "label", "What it is, such as work or personal (repeatable). Only machines that accept every label get anything of it: its files, its history, its log")
	fs.Var(&o.seats, "seat", "Hold this seat while anything of the job runs, as name or name=count (repeatable). Seats are things the fleet has a counted number of, such as a licence (takt fleet set --seats); the job waits until enough are free")
	o.features = fs.String("feature", "", "What it needs, comma-separated: darwin, windows (windows-vm for a fresh Windows VM, windows-native for a Windows machine of the fleet), xcode, ios-simulator, browser, arm64, amd64, or a GPU capability (cuda, nvenc, vaapi, vulkan, opengl, rocm, metal), or tool:NAME for a machine that has the program NAME, like tool:ffmpeg. Never a machine")
	o.priority = fs.String("priority", "P1", "P0 landing, P1 checks (the default), P2 explore, P3 idle. A P2 or P3 job that waits 30 minutes moves up one class")
	o.timeout = fs.Int("timeout", 3600, "Stop it after this many seconds (default 3600)")
	o.here = fs.Bool("here", false, "Run on this machine, in your checkout as it is. Only for this machine's running services (a dev server, the local database, a browser against the local app) or attached devices. Uses the worker environment and a rebuilt PATH, plus this session's display and bus. Pass shell variables with --env")
	o.machine = fs.String("machine", "", "Run on this machine only, to test it. Jobs otherwise say what they need, never a machine")
	o.cwd = fs.String("cwd", "", "Run from this directory instead of the current one")
	fs.Var(&o.with, "with", "Build against another local git repository, uncommitted changes included, placed beside the job's checkout as it sits here. Repeatable")
	fs.Var(&o.forward, "forward", "Reach a port the job opens on 127.0.0.1 of this machine, while it runs: PORT, or LOCAL:PORT for another port here. Repeatable. Only this machine reaches it, and only for a native job")
	fs.Var(&o.env, "env", "Pass NAME, or NAME=VALUE, to the job. Repeatable. Secrets go in takt.yml")
	fs.Var(&o.artifacts, "artifact", "Copy a file, folder or glob back after the job, passed or failed. Repeatable. A failed job also brings back up to 10 screenshots its log names under tmp/screenshots/ or tmp/capybara/")
	o.group = fs.String("group", "", "Share a group ID with related jobs: when one fails, Takt cancels the others")
	o.noCache = fs.Bool("no-cache", false, "Run afresh: join no identical running job, and run a project's Windows setup again even if it failed")
	o.detach = fs.Bool("detach", false, "Queue it, print its ID and state on stdout, and return")
	o.asJSON = fs.Bool("json", false, "With --detach: print the job as JSON instead")
	o.quiet = fs.Bool("q", false, "With --detach: print only its ID")
	o.canary = fs.String("canary", "", "Run with this staged takt build (Takt's deploy canary)")
	o.fromHook = fs.String("from-hook", "", "Set by Takt's agent hook when it moved a command into this job")
	return o
}

func defineMXCFlag(fs *flag.FlagSet) *bool {
	return fs.Bool("mxc", false, "Only test MXC isolation under the current account, without contacting the coordinator")
}

func defineJSONFlag(fs *flag.FlagSet) *bool {
	return fs.Bool("json", false, "Print JSON instead, which is stable to parse")
}

type logsOptions struct {
	follow *bool
	until  *string
}

// defineLogsFlags lists takt logs' flags for its help; parseLogsArgs
// parses them, -f after the job's ID included.
func defineLogsFlags(fs *flag.FlagSet) *logsOptions {
	o := &logsOptions{}
	o.follow = fs.Bool("follow", false, "Print the log as the job writes it, and exit with the job's code when it ends. -f for short")
	fs.BoolVar(o.follow, "f", false, "")
	o.until = fs.String("until", "", "Wait until a line matches this regular expression, print it, and exit 0. Exits 1 if the job ends first")
	return o
}

type joinOptions struct {
	name, host                                *string
	notUsed, noAgents, perUser, whole, tunnel *bool
	tunnelPort                                *int
}

func defineJoinFlags(fs *flag.FlagSet) *joinOptions {
	o := &joinOptions{}
	o.name = fs.String("name", "", "The machine's name in the fleet (default: the host's short name)")
	o.notUsed = fs.Bool("not-used", false, "Join it with Run jobs here off: Takt sends it no fleet job until you turn that on")
	o.host = fs.String("host", "", "The coordinator address the host dials: a tailnet name, or a public or tunnel address")
	o.tunnel = fs.Bool("tunnel", false, "Join it through a reverse SSH tunnel this coordinator keeps open, for a host that can't reach it")
	o.tunnelPort = fs.Int("tunnel-port", 7743, "The port the tunnel listens on, on the host's 127.0.0.1 (default 7743)")
	o.perUser = fs.Bool("user", false, "Install Takt there for your login alone, with no administrator")
	o.whole = fs.Bool("whole-machine", false, "On a Mac: install for the whole machine, from boot, for Linux container jobs only")
	o.noAgents = fs.Bool("no-agents", false, "Don't install Takt's skill and MCP server for the coding agents there")
	return o
}

type joinCommandOptions struct {
	windows, notUsed *bool
	host, replace    *string
}

func defineJoinCommandFlags(fs *flag.FlagSet) *joinCommandOptions {
	o := &joinCommandOptions{}
	o.windows = fs.Bool("windows", false, "Print only the Windows (PowerShell) line, on stdout")
	o.notUsed = fs.Bool("not-used", false, "Join the machine with Run jobs here off: Takt sends it no fleet job until you turn that on")
	o.host = fs.String("host", "", "The coordinator address the machine fetches the installer from and dials first, such as a tailnet name")
	o.replace = fs.String("replace", "", "Join the machine as `MACHINE`, in place of the machine in the fleet by that name, which stops being part of it")
	return o
}

type setupOptions struct {
	perUser, noAgents, asCoordinator, whole, dryRun *bool
	cache                                           *string
	move                                            moveFlags
}

func defineSetupFlags(fs *flag.FlagSet) *setupOptions {
	o := &setupOptions{}
	o.perUser = fs.Bool("user", false, "Set Takt up for you alone, with no administrator. It runs while you are logged in")
	o.whole = fs.Bool("whole-machine", false, "On a Mac: set Takt up for the whole machine, from boot, for Linux container jobs only")
	o.asCoordinator = fs.Bool("coordinator", false, "Run a coordinator here even though this machine's worker belongs to another fleet")
	o.cache = fs.String("cache", "", "For the whole machine: keep Takt's cache (images, build caches, VM images) in this folder")
	o.noAgents = fs.Bool("no-agents", false, "Don't install Takt's skill and MCP server for this machine's coding agents")
	o.move = addMoveFlags(fs)
	o.dryRun = fs.Bool("dry-run", false, "Say what takt setup would set up here, and change nothing")
	return o
}

type serveOptions struct{ web, link *string }

func defineServeFlags(fs *flag.FlagSet) *serveOptions {
	defaultWeb := coord.DefaultWebAddr
	if envWeb, ok := os.LookupEnv("TAKT_WEB_ADDR"); ok {
		defaultWeb = envWeb
	}
	return &serveOptions{
		web:  fs.String("web", defaultWeb, "Serve the dashboard on this address. Empty turns it off; 0.0.0.0:7742 shares it"),
		link: fs.String("link", coord.DefaultLinkAddr, "Let workers dial in, and fetch the installer, on this address. Empty turns it off"),
	}
}

type skillInstallOptions struct {
	agents        *string
	noMCP, noHook *bool
}

func defineSkillInstallFlags(fs *flag.FlagSet) *skillInstallOptions {
	return &skillInstallOptions{
		agents: fs.String("agents", "all", "Comma-separated: claude, codex, cursor, antigravity, agents (the shared ~/.agents folder), or all (every one found here, the default)"),
		noMCP:  fs.Bool("no-mcp", false, "Leave out Takt's MCP server"),
		noHook: fs.Bool("no-hook", false, "Leave out Takt's hooks: the one that moves heavy shell commands into Takt jobs, and the one that protects each session as it starts"),
	}
}

type initOptions struct{ agents, noAgents *bool }

func defineInitFlags(fs *flag.FlagSet) *initOptions {
	return &initOptions{
		agents:   fs.Bool("agents", false, "Add or update the repository's Takt files for agents without asking"),
		noAgents: fs.Bool("no-agents", false, "Don't add or offer the repository's Takt files for agents"),
	}
}

type machineSetOptions struct {
	wakeCommand, sleepCommand                        *string
	auto, jobs, interactive, windows, macos, linuxVM *string
	// submit is --trusted (--submit before): whether commands there may
	// use and change the rest of the fleet.
	submit, acceptLabels *string
	seatLocks            *stringListFlag
	// The values beside the switches: "" is not asked, "default" Takt's own.
	autoAfter, keepCores, keepMem *string
}

func defineMachineSetFlags(fs *flag.FlagSet) *machineSetOptions {
	o := &machineSetOptions{
		wakeCommand:  fs.String("wake-command", "", "Coordinator command to start an overflow worker (set both commands, or clear both with empty strings)"),
		sleepCommand: fs.String("sleep-command", "", "Coordinator command to stop the worker when idle"),
		jobs:         fs.String("jobs", "", "Run jobs there, or nothing (its running jobs go back to the queue)"),
		auto:         fs.String("auto-sleep", "", "Sleep it when idle (after 10 minutes unless --auto-sleep-after says otherwise), and wake it when queued work needs it"),
		autoAfter:    fs.String("auto-sleep-after", "", "How long it stays idle before auto-sleep puts it to sleep, such as 5m or 1h, from 1m to 24h (default: 10m)"),
		interactive:  fs.String("interactive", "", "Someone uses it: Takt keeps cores and memory free for them, and runs jobs at the lowest priority"),
		keepCores:    fs.String("interactive-cores", "", "How many cores Interactive mode keeps free, from 1 to all but one (default: 2, or 1 on a machine with 4 or fewer)"),
		keepMem:      fs.String("interactive-mem", "", "How much memory Interactive mode keeps free, such as 8G, from 1G to all but 1G (default: 4G)"),
		submit:       fs.String("trusted", "", "Trust commands on it with the rest of the fleet. On by default. When off, its jobs automatically stay on that machine with the requested isolation, no --here flag needed. Commands there can still read status and wait on their own jobs, but can't cancel others' jobs, sleep and wake other machines, change their settings, or add and remove machines. Any trusted machine changes it for any machine; one that isn't trusted can't make itself trusted"),
		acceptLabels: fs.String("accept-labels", "", "Take only jobs whose every label is in this comma-separated list, and never a job without a label. Nothing of another job reaches the machine. An empty value takes every job. Jobs running there finish"),
		seatLocks:    new(stringListFlag),
		windows:      fs.String("windows", "", "Run Windows jobs there in VMs (x86_64 Linux with KVM, or Windows). Off by default. Off deletes its Windows image"),
		macos:        fs.String("macos", "", "Use host tools (native), enable the optional Xcode VM alongside MXC (on, about 71 GB), or disable shipped macOS jobs (off)"),
		linuxVM:      fs.String("linux-vm", "", "Enable a Linux VM for containers on Mac or Windows (off by default)"),
	}
	fs.Var(o.seatLocks, "seat-lock", "Share a seat there with programs outside Takt, as 'seat=folder' (repeatable). A job that holds the seat starts only once it has made that folder, and waits while somebody else has it. ~ is the home folder of the account its worker runs as, so quote it. A worker started with another home folder needs the whole path. 'seat=' takes the lock away again")
	// Scripts written before the rename still say --submit.
	fs.StringVar(o.submit, "submit", "", "--trusted, by its older name")
	return o
}

type fleetSetOptions struct {
	rerunDefault, startLimit, callerLease, seats *string
	memory                                       memorySetOptions
}

func defineFleetSetFlags(fs *flag.FlagSet) *fleetSetOptions {
	return &fleetSetOptions{
		startLimit:   fs.String("start-limit", "", "How long a job's command may take to start once its files are on the machine (30s). Past it the job goes to another machine that can take it. off lets it wait there"),
		callerLease:  fs.String("caller-lease", "", "How long a job goes on while the computer its takt run is on sleeps or is off the network (30m). An empty value goes back to that. A takt run that ended while its computer is there takes its job along after 60 seconds"),
		rerunDefault: fs.String("rerun-default", "", "The rerun policy of jobs that set none: always, before-start or never. An empty value goes back to always. Jobs already submitted keep theirs"),
		seats:        fs.String("seats", "", "Every seat the fleet has, as name=count separated by commas. This replaces the list; an empty value has none"),
		memory:       defineMemorySetFlags(fs),
	}
}

type machineDrainOptions struct{ remove, cancel *bool }

func defineMachineDrainFlags(fs *flag.FlagSet) *machineDrainOptions {
	return &machineDrainOptions{
		remove: fs.Bool("remove", false, "Remove it from the fleet once its running jobs end, as takt remove does"),
		cancel: fs.Bool("cancel", false, "Stop draining it: it takes jobs again"),
	}
}

type agentOptions struct {
	account, resumeAccount *string
	name, memHigh, memMax  *string
	herdr                  *bool
}

func defineAgentFlags(fs *flag.FlagSet) *agentOptions {
	return &agentOptions{
		resumeAccount: fs.String("resume-account", "", "Keep this conversation’s account unless the active account shares its history"),
		account:       fs.String("account", "", "Use this account for this session without changing the default"),
		herdr:         fs.Bool("herdr", false, "Start a kept Herdr Core terminal and attach when interactive"),
		name:          fs.String("name", "", "Name its scope (default: the command's name)"),
		memHigh:       fs.String("mem-high", "", "On Linux, slow the session down above this much memory, such as 12G (default: a fifth of the machine's memory, at least 4G)"),
		memMax:        fs.String("mem-max", "", "Cap the session at this much memory, such as 16G (default: a quarter of it, at least 2G more)"),
	}
}

func defineProtectFlags(fs *flag.FlagSet) *bool {
	return fs.Bool("self", false, "Protect the agent session that runs this command")
}

func defineCancelFlags(fs *flag.FlagSet) *bool {
	return fs.Bool("if-queued", false, "Only while it waits in the queue")
}

func defineDrainFlags(fs *flag.FlagSet) *bool {
	return fs.Bool("cancel", false, "Start jobs again now")
}

type uninstallOptions struct{ keep, remove *bool }

func defineUninstallFlags(fs *flag.FlagSet) *uninstallOptions {
	return &uninstallOptions{
		keep:   fs.Bool("keep-account", false, "Keep the takt account (Takt set up for the whole machine)"),
		remove: fs.Bool("remove-account", false, "Remove the takt account without asking (Takt set up for the whole machine)"),
	}
}

func defineSetupInteractiveFlags(fs *flag.FlagSet) {
	fs.String("user", "", "The user Takt's worker runs as (default: the user who ran sudo)")
}

// commands are takt's commands, in the order takt help lists them.
var commands = []*command{
	// Jobs
	{
		name: "run", group: "Jobs", passthrough: true,
		summary: "Run a command as a job and wait for it",
		about:   "Run a command as a Takt job and wait for it.",
		details: "Takt ships your Git working tree, including uncommitted changes. Portable jobs use the project image or an offline Linux MXC sandbox. macOS and Windows jobs use MXC or a VM. Local execution requires --here. The job's output, its error output included, goes to stdout as the job wrote it. What Takt says, such as an image it builds, and what the project's prepare step prints go to stderr. When the job ends, takt run prints what it used and exits with the command's exit code. When the job waits on something only a person can change, such as a machine with Run jobs here off, and nothing prints to a terminal, it stops waiting after 30 seconds: it says why and exits 75, and the job stays queued. A job with --rerun before-start or never is taken out of the queue instead, so exit 75 means it never started and never will; if Takt can't confirm that, it exits 76. For such a job Ctrl+C and SIGTERM say whether it had started." +
			"\n\nThe job's ID comes first, on stderr: \"takt: job ID queued\". takt wait ID waits for it from anywhere. With --detach, takt run prints \"ID STATE\" on stdout and returns at once." +
			"\n\nA single word that names a job in the project's takt.yml runs that job. Anything else runs as a command." +
			"\n\nIf the session that ran takt run goes away, Takt cancels its job; from another computer that takes a minute, and with --rerun always (the default) a job that already runs finishes. While that computer sleeps or is off the network its jobs go on, for 30 minutes unless takt fleet set --caller-lease says otherwise. A --detach job keeps running on its own." +
			"\n\nA coordinator that restarts or is away for some minutes changes nothing: takt run waits. After 30 minutes without an answer (TAKT_COORDINATOR_GONE_AFTER=2h in the environment sets another time) it stops waiting and exits 76. The job may have run or may still run, and takt wait has its result once the coordinator is back." +
			"\n\nIf no coordinator answers, the job runs in your checkout under its memory cap, and says so. A job for another machine or operating system stops with an error. A refusal always stops the job." +
			"\n\nInside a Takt job, takt run runs its command in that job, under its limits, unless it asks for something that job may lack (a --feature, --here, --detach and the like).",
		examples: []string{
			`takt run --name "api: tests" -- go test ./...`,
			`takt run --name "ios: tests" --feature xcode -- xcodebuild test`,
			`takt run --detach --group pr-88 -- npm run lint`,
			`takt run test                 # the job called test in takt.yml`,
		},
		usage: []string{"takt run [options] -- COMMAND...", "takt run [options] JOB"},
		flags: func(fs *flag.FlagSet) { defineRunFlags(fs) },
		options: []optionGroup{
			{"What the job needs", []string{"name NAME", "mem SIZE", "cores N", "gpu-mem MB", "feature LIST", "isolation MODE", "priority CLASS", "timeout SECONDS", "rerun POLICY", "label NAME", "seat NAME=N"}},
			{"Where it runs", []string{"here", "cwd DIR", "with DIR"}},
			{"What it takes and brings back", []string{"env NAME[=VALUE]", "artifact PATH", "forward PORT"}},
			{"Alongside other jobs", []string{"group ID", "no-cache"}},
			{"Waiting", []string{"detach", "json", "q"}},
		},
		internal: []string{"canary", "from-hook", "machine"},
	},
	{
		name: "wait", group: "Jobs",
		summary: "Wait for a job and print how it ended",
		about:   "Wait for a job and print how it ended.",
		details: "takt wait prints one line: the job's ID, its state, its exit code and what it used. It brings back the job's artifacts, then exits with the job's exit code. When the job waits on something only a person can change, such as a machine with Run jobs here off, and nothing prints to a terminal, it stops waiting after 30 seconds: it says why and exits 75, and the job stays queued." +
			"\n\nUse it for a job started with takt run --detach, or one whose takt run you lost. It waits through a coordinator restart, and ends with exit code 76 once the coordinator hasn't answered for 30 minutes, as takt run does. TAKT_COORDINATOR_GONE_AFTER=2h in the environment sets another time.",
		examples: []string{"takt wait 20261203-142210-8c1f3a2e", "takt wait --json 20261203-142210-8c1f3a2e"},
		usage:    []string{"takt wait [--json] ID"},
		flags:    func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options:  []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "logs", group: "Jobs",
		summary: "Print or follow a job's log",
		about:   "Print a job's log, follow it, or wait for a line in it.",
		details: "Plain takt logs prints the log so far: the job's output on stdout, and what Takt said of it on stderr. --follow prints it as the job writes it and exits with the job's code when it ends." +
			"\n\n--until waits for a line partway through a running job, such as a dev server's ready line. It prints the first line that matches and exits 0, while the job runs on. If the job ends first, it says how the job ended, prints the end of its log, and exits 1. Use it instead of a loop of takt logs and sleep.",
		examples: []string{
			"takt logs 20261203-142210-8c1f3a2e",
			"takt logs 20261203-142210-8c1f3a2e -f",
			"takt logs 20261203-142210-8c1f3a2e --until 'Listening on'",
		},
		usage:    []string{"takt logs ID [--follow] [--until REGEX]"},
		flags:    func(fs *flag.FlagSet) { defineLogsFlags(fs) },
		options:  []optionGroup{{"How much", []string{"follow", "until REGEX"}}},
		internal: []string{"f"},
	},
	{
		name: "forward", group: "Jobs",
		summary: "Reach a running job's ports from this machine",
		about:   "Reach the ports a job listens on at 127.0.0.1 of this machine.",
		details: "It waits until the job listens, prints where each port is here, and runs until the job ends or you stop it. Give ports to pick them, or none for those takt run --forward named, else every port the job listens on. When a port is taken here, it uses the next free one and says so. LOCAL:PORT picks the port here." +
			"\n\nThe connection goes through the coordinator over the links that are there already, so the job's machine opens no port. An open connection waits out a network drop or a coordinator restart of up to 10 minutes; a restart of the worker's Takt ends it. Only the machine that submitted the job reaches its ports, and any program on that machine can. It works for native jobs, not for jobs in containers or VMs.",
		examples: []string{
			"takt forward 20261203-142210-8c1f3a2e",
			"takt forward 20261203-142210-8c1f3a2e 3000 15432:5432",
		},
		usage: []string{"takt forward ID [PORT | LOCAL:PORT]..."},
	},
	{
		name: "cancel", group: "Jobs",
		summary: "Cancel a job",
		about:   "Cancel a job.",
		details: "A queued job leaves the queue. A running one gets TERM, then KILL 10 seconds later." +
			"\n\nWith --if-queued it cancels only a job that waits in the queue, and leaves one alone that a machine has already, whether its command began or not. Exit 0 says it is out of the queue and won't run; asked again, it says so again. Exit 76 says it was left alone or was over, 3 that there is no such job, and 4 that no coordinator answered within 30 seconds: the job may be out of the queue all the same, so ask again." +
			"\n\nA job with --rerun before-start or never that --if-queued cancelled has not run at all. One with --rerun always may be back in the queue after a run that its machine cut short." +
			"\n\nA takt without this option exits 2 and cancels nothing.",
		usage:   []string{"takt cancel [--if-queued] ID"},
		options: []optionGroup{{"Which", []string{"if-queued"}}},
		flags:   func(fs *flag.FlagSet) { defineCancelFlags(fs) },
	},
	{
		name: "artifacts", group: "Jobs",
		summary: "Copy a finished job's files back",
		about:   "Copy a finished job's --artifact files into its checkout.",
		details: "takt run and takt wait do this by themselves. Use takt artifacts for a job whose run you lost.",
		usage:   []string{"takt artifacts ID"},
	},
	{
		name: "status", group: "Jobs",
		summary: "Your jobs, the machines and the queue",
		about:   "Show your jobs, the machines and the queue.",
		details: "Your own jobs come first: those running and queued, and the last five that ended, from this checkout or, with TAKT_SESSION set, from this agent session. Then each machine, with the cores and memory its jobs have booked. Then everyone else's queue, most urgent first, by name and project, never by command line." +
			"\n\n-v adds the full reason each job waits, every queued job, and the fleet's statistics. --json prints the whole status for programs.",
		examples: []string{"takt status", "takt status -v", "takt status --json"},
		usage:    []string{"takt status [-v] [--json]"},
		flags:    func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options:  []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "capabilities", group: "Jobs",
		summary: "What jobs can ask for, and where it runs",
		about:   "Show what jobs can ask for, and which machines can run it.",
		details: "For each feature a job can name, takt capabilities lists the machines that have it, and for those that could but don't, what they lack and the command that changes it.",
		usage:   []string{"takt capabilities [--json]"},
		flags:   func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options: []optionGroup{{"Output", []string{"json"}}},
	},

	// Machines
	{
		name: "herdr", group: "Machines",
		summary: "Set up Herdr to start agents with Takt",
		about:   "Start protected agent terminals with personal scratch folders.",
		usage:   []string{"takt herdr setup"},
	},
	{
		name:    "herdr setup",
		summary: "Prepare the existing Herdr agent launchers",
		about:   "Enable agent sessions in Herdr TUI and Core for this user.",
		details: "Run on the agent host. This installs launchers for new shells and Herdr Core login environments, checks registered profiles and installs recovery hooks for supported agents on Linux. Run it again after adding an agent or profile. Existing menu entries keep their names and shortcuts.",
		usage:   []string{"takt herdr setup"},
	},
	{
		name: "join", group: "Machines",
		summary: "Add a machine over SSH",
		about:   "Add a machine to the fleet over SSH, in one step.",
		details: "Run it on the coordinator's machine. takt join uses your own SSH config and keys. It checks that the host can reach the coordinator, trying each address the coordinator answers at, installs Takt there with a join token already approved, and waits until the machine is online." +
			"\n\nWithout SSH, run takt join-command and paste its line on the other machine.",
		examples: []string{
			"takt join build-box",
			"takt join vps-1 --tunnel",
			"takt join laptop --host laptop.tailnet.example --not-used",
		},
		usage: []string{"takt join HOST [options]"},
		flags: func(fs *flag.FlagSet) { defineJoinFlags(fs) },
		options: []optionGroup{
			{"The machine", []string{"name NAME", "not-used", "no-agents", "user", "whole-machine"}},
			{"How it reaches the coordinator", []string{"host ADDRESS", "tunnel", "tunnel-port PORT"}},
		},
	},
	{
		name: "join-command", group: "Machines",
		summary: "Print the line that adds a machine without SSH",
		about:   "Print the line that joins another machine to this fleet.",
		details: "Paste the line on the other machine as it is. It works once: the machine that joins with it gets a credential of its own, and the line's token stops working. A machine can't join under the name of a machine that is in the fleet. To put a machine back after it was wiped or replaced, keeping its name and settings, print its line with --replace NAME; or takt remove NAME first, and it joins as a new machine. It names the coordinator by its IP address, which needs nothing on the other machine, and the worker also tries the coordinator's other addresses, its .local and tailnet names among them. takt join-command also prints a join code for the one-line installer, which asks for one.",
		usage:   []string{"takt join-command [--windows] [--not-used] [--host ADDRESS] [--replace MACHINE]"},
		flags:   func(fs *flag.FlagSet) { defineJoinCommandFlags(fs) },
		options: []optionGroup{{"The line", []string{"windows", "not-used", "host ADDRESS", "replace MACHINE"}}},
	},
	{
		name: "approve", group: "Machines",
		summary:  "Let a machine that asked join, or list those asking",
		about:    "Let a machine that asked to join the fleet in.",
		details:  "A machine running the installer asks to join with a short code, shown on both machines. Approve it only if the codes match. Requests expire after 15 minutes. With no code, takt approve lists the machines asking.",
		examples: []string{"takt approve", "takt approve K7P-4QX"},
		usage:    []string{"takt approve [--json]", "takt approve CODE"},
		flags:    func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options:  []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "deny", group: "Machines",
		summary: "Turn away a machine that asked to join",
		about:   "Turn away a machine that asked to join the fleet.",
		usage:   []string{"takt deny CODE"},
	},
	{
		name: "machine", group: "Machines",
		summary: "Change a machine: jobs, drain, auto-sleep, Interactive, VMs",
		about:   "Change how Takt uses a machine.",
		details: "Any machine in the fleet can change any machine's settings. A machine that isn't trusted can change only its own, and can't make itself trusted.",
		usage:   []string{"takt machine set MACHINE OPTION on|off...", "takt machine set MACHINE OPTION VALUE...", "takt machine drain MACHINE [--remove | --cancel]", "takt machine check MACHINE"},
	},
	{
		name: "machine set", group: "Machines",
		summary: "Turn jobs, auto-sleep, Interactive or VMs on or off",
		about:   "Change a machine's settings.",
		details: "Most options take on or off. --auto-sleep-after, --interactive-cores and --interactive-mem take a value, or default for Takt's own, and stay set while their switch is off. On a joined machine, takt machine set --jobs on|off with no machine changes that machine. --trusted says whether commands on a machine may send jobs to the others and change the fleet. A machine that isn't trusted can't make itself trusted.",
		examples: []string{
			"takt machine set mac-mini --interactive on",
			"takt machine set mac-mini --interactive-cores 4 --interactive-mem 8G",
			"takt machine set build-box --jobs off",
			"takt machine set build-box --windows on --auto-sleep on",
			"takt machine set build-box --auto-sleep-after 30m",
			"takt machine set guest-laptop --trusted off",
			"takt machine set home-server --accept-labels personal",
			"takt machine set build-box --seat-lock 'unity=~/unity.lock'",
			"takt machine set burst-1 --wake-command 'gcloud compute instances start burst-1 --zone europe-west4-a' --sleep-command 'gcloud compute instances stop burst-1 --zone europe-west4-a'",
		},
		usage: []string{"takt machine set MACHINE OPTION on|off...", "takt machine set MACHINE OPTION VALUE..."},
		flags: func(fs *flag.FlagSet) { defineMachineSetFlags(fs) },
		options: []optionGroup{
			{"Overflow workers", []string{"wake-command COMMAND", "sleep-command COMMAND"}},
			{"How Takt uses it", []string{"jobs on|off", "auto-sleep on|off", "auto-sleep-after TIME", "interactive on|off", "interactive-cores N", "interactive-mem SIZE", "accept-labels LIST", "seat-lock SEAT=FOLDER"}},
			{"What it may ask of the fleet", []string{"trusted on|off"}},
			{"What it runs in VMs", []string{"windows on|off", "macos native|on|off", "linux-vm on|off"}},
		},
		internal: []string{"submit"}, // --trusted's name before the rename
	},
	{
		name: "machine drain", group: "Machines",
		summary: "Let a machine's running jobs finish, and send it no new one",
		about:   "Let a machine's running jobs finish, and send it no new one.",
		details: "Unlike takt machine set MACHINE --jobs off, which sends its running jobs back to the queue, a drain lets them finish. With --remove, Takt removes the machine from the fleet once they have, as takt remove does. takt machine drain MACHINE --cancel, or --jobs on, lets it take jobs again.",
		examples: []string{
			"takt machine drain build-box",
			"takt machine drain build-box --remove",
			"takt machine drain build-box --cancel",
		},
		usage:   []string{"takt machine drain MACHINE [--remove | --cancel]"},
		flags:   func(fs *flag.FlagSet) { defineMachineDrainFlags(fs) },
		options: []optionGroup{{"The drain", []string{"remove", "cancel"}}},
	},
	{
		name: "machine check", group: "Machines",
		summary: "Read a machine's power settings again",
		about:   "Read a machine's power settings again, and say whether it can auto-sleep.",
		usage:   []string{"takt machine check MACHINE"},
	},
	{
		name: "machine setup-interactive", group: "",
		summary: "Let Interactive mode slow container jobs too (Linux, once, as root)",
		about:   "Let Interactive mode slow down container jobs too.",
		details: "Run it once, as root, on Linux. Container jobs then start in Takt's own slice, and the worker's user may set its weights.",
		usage:   []string{"sudo takt machine setup-interactive [--user USER]"},
		flags:   defineSetupInteractiveFlags,
		options: []optionGroup{{"Who", []string{"user USER"}}},
	},
	{
		name: "fleet", group: "Machines",
		summary: "Show or change the settings of the whole fleet",
		about:   "Show the settings that hold for the whole fleet.",
		usage:   []string{"takt fleet [--json]", "takt fleet set OPTION VALUE...", "takt fleet free-seat JOB"},
		flags:   func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options: []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "fleet set", group: "Machines",
		summary:  "Change the settings of the whole fleet",
		about:    "Change the settings that hold for the whole fleet.",
		details:  "Only a trusted machine can change them. An empty value goes back to Takt's own.",
		examples: []string{"takt fleet set --rerun-default before-start", "takt fleet set --seats unity=1,test-phone=2", "takt fleet set --memory-policy held", "takt fleet set --unknown-mem 16G --light-families 'terraform,npm run lint'"},
		usage:    []string{"takt fleet set OPTION VALUE..."},
		flags:    func(fs *flag.FlagSet) { defineFleetSetFlags(fs) },
		options: []optionGroup{
			{"Jobs", []string{"rerun-default POLICY", "start-limit TIME", "caller-lease TIME", "seats LIST"}},
			{"Memory", []string{"memory-policy POLICY", "unknown-mem SIZE", "light-mem SIZE", "heavy-mem SIZE", "native-limit SIZE", "safety-mem SIZE", "light-families LIST", "heavy-families LIST"}},
		},
	},
	{
		name: "fleet free-seat", group: "Machines",
		summary: "Give back the seat of a job whose machine can't",
		about:   "Give back the seats of a job that is over, without proof that nothing of it still runs.",
		details: "Takt frees a seat by itself once the job's machine proves that none of its processes is left. A machine that is gone for good never will. Make sure nothing of the job runs there before you use this: two copies of what the seat stands for may run at once.",
		usage:   []string{"takt fleet free-seat JOB"},
	},
	{
		name: "sleep", group: "Machines",
		summary: "Put a machine to sleep now",
		about:   "Put a machine to sleep now.",
		details: "takt wake MACHINE brings it back. So does queued work that needs it, when auto-sleep is on.",
		usage:   []string{"takt sleep MACHINE"},
	},
	{
		name: "wake", group: "Machines",
		summary: "Wake a machine now",
		about:   "Wake a sleeping machine now.",
		details: "Takt sends the machine a Wake-on-LAN packet and waits for its worker to come back.",
		usage:   []string{"takt wake MACHINE"},
	},
	{
		name: "remove", group: "Machines",
		summary: "Remove a machine from the fleet",
		about:   "Remove a machine from the fleet.",
		details: "takt remove revokes the machine, cancels its jobs and closes its tunnel. Its worker uninstalls itself when it next connects, and takt remove says what that leaves behind.",
		usage:   []string{"takt remove MACHINE"},
	},

	// Setup
	{
		name: "init", group: "Setup",
		summary: "Set up this project: say how Takt runs it, write takt.yml",
		about:   "Say how Takt runs this project, and write a takt.yml if it has none.",
		details: "takt init looks for the project's image: a .devcontainer or a Dockerfile. Without one, portable jobs require an offline Linux MXC sandbox. The takt.yml it writes is all comments, to fill in." +
			"\n\nIt also offers the repository's own Takt files for agents: a pointer to Takt's skill in .claude/skills/takt and a short Takt section in AGENTS.md, so teammates and cloud agents learn Takt from the repository. In a terminal it asks first; --agents adds them without asking, and --no-agents leaves them out. It is safe to run again.",
		usage:   []string{"takt init [--agents | --no-agents]"},
		flags:   func(fs *flag.FlagSet) { defineInitFlags(fs) },
		options: []optionGroup{{"Files for agents", []string{"agents", "no-agents"}}},
	},
	{
		name: "doctor", group: "Setup",
		summary: "Check this machine, its agents and this project",
		about:   "Check this machine, its coding agents and this project.",
		details: "takt doctor checks that this takt matches the coordinator, that this machine's worker is connected and ready, that each coding agent has Takt's skill, MCP server and hooks (as takt skill status reports them), and that this project has an image. Each problem comes with the command that fixes it." +
			"\n\nWith --mxc it unpacks the bundled helper into the local cache and runs the isolation probe in a temporary workspace. Default checks only read. It exits 1 when it finds a problem. What comes by itself, such as a VM image still downloading, shows as getting ready (…) and isn't one.",
		usage:   []string{"takt doctor [--mxc] [--json]"},
		flags:   func(fs *flag.FlagSet) { defineMXCFlag(fs); defineJSONFlag(fs) },
		options: []optionGroup{{"Checks", []string{"mxc"}}, {"Output", []string{"json"}}},
	},
	{
		name: "setup", group: "Setup",
		summary: "Make this machine the coordinator",
		about:   "Set up this machine as a fleet's coordinator.",
		details: "takt setup installs the coordinator, this machine's worker, Takt's slices on Linux, and protection and scratch for supported agents in your login shell. It also installs skills, hooks and MCP servers where supported. The installer runs it for you." +
			"\n\nBy default Takt runs for the whole machine, from boot, as an account of its own: sudo asks once. --user sets it up for you alone. On a Mac it sets Takt up for you by default, because macOS VMs run only from a login. On a Mac set up for the whole machine, sudo takt setup --user moves Takt back to you, keeping its worker, settings and caches." +
			"\n\nOn a machine whose worker belongs to another fleet, takt setup moves that worker to the machine-wide install and runs no coordinator here, unless you pass --coordinator." +
			"\n\nOther machines join with takt join HOST, or by running the installer there.",
		usage: []string{"takt setup [options]"},
		flags: func(fs *flag.FlagSet) { defineSetupFlags(fs) },
		options: []optionGroup{
			{"Who it runs for", []string{"user", "whole-machine", "coordinator", "no-agents"}},
			{"Before changing anything", []string{"dry-run"}},
			{"Where it keeps things", []string{"cache DIR"}},
			{"Moving from a per-user install", []string{"wait DURATION", "running WHAT", "copy-cache"}},
		},
	},
	{
		name: "skill", group: "Setup",
		summary: "Install, check or remove Takt's skill for your agents",
		about:   "Install, check or remove Takt's skill, MCP server and hooks for your coding agents.",
		usage:   []string{"takt skill install [options]", "takt skill status [--json]", "takt skill remove", "takt skill print"},
	},
	{
		name: "skill install", group: "Setup",
		summary: "Write the skill for your agents, with its MCP server and hooks",
		about:   "Write Takt's skill for your coding agents, register its MCP server, and add their hooks.",
		details: "takt skill install writes the skill this takt carries, registers Takt's MCP server, and adds Takt's hooks to Claude Code's ~/.claude/settings.json and Codex's ~/.codex/hooks.json when they are installed. Codex runs the hooks once you trust them in /hooks. It is safe to run again. Start a new agent session afterwards: open ones don't see the change.",
		usage:   []string{"takt skill install [--agents LIST] [--no-mcp] [--no-hook]"},
		flags:   func(fs *flag.FlagSet) { defineSkillInstallFlags(fs) },
		options: []optionGroup{{"What it installs", []string{"agents LIST", "no-mcp", "no-hook"}}},
	},
	{
		name: "skill status", group: "Setup",
		summary: "Say what Takt set up for each agent, and what fixes the rest",
		about:   "Say, for each coding agent, the state of Takt's skill, MCP server and hooks.",
		details: "For each coding agent Takt knows, takt skill status says whether it is found here and the state of Takt's skill, MCP server and hooks for it, then the command that fixes what isn't set up. In a repository, it reports the repository's own Takt files too (takt init --agents)." +
			"\n\nIt only reads. It exits 1 when something needs fixing.",
		usage:   []string{"takt skill status [--json]"},
		flags:   func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options: []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "skill remove", group: "Setup",
		summary: "Remove Takt's skill, MCP server and hooks from your agents",
		about:   "Remove Takt's skill, MCP server and hooks from every coding agent here.",
		details: "A skill, hook or MCP server you added yourself stays. takt skill install adds Takt's again.",
		usage:   []string{"takt skill remove"},
	},
	{
		name: "skill print", group: "Setup",
		summary: "Print the skill this takt carries",
		about:   "Print the skill this takt carries.",
		usage:   []string{"takt skill print"},
	},
	{
		name: "version", group: "Setup",
		summary: "Print Takt's version and the coordinator's",
		about:   "Print this takt's version, and the coordinator's.",
		details: "In a terminal, takt version prints its version, the date of its commit, and the version the coordinator runs. Piped, it prints only its own version, for scripts. --json prints everything.",
		usage:   []string{"takt version [--json]", "takt --version"},
		flags:   func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options: []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "uninstall", group: "Setup",
		summary: "Remove Takt from this machine",
		about:   "Remove Takt from this machine.",
		details: "takt uninstall removes Takt's services, files and program, and what it added for your coding agents. On a worker of another machine's coordinator it tells that coordinator to forget this machine, or, when it can't reach it, prints the takt remove line to run there.",
		usage:   []string{"takt uninstall [--keep-account | --remove-account]"},
		flags:   func(fs *flag.FlagSet) { defineUninstallFlags(fs) },
		options: []optionGroup{{"The takt account", []string{"keep-account", "remove-account"}}},
	},

	// Agents
	{
		name: "accounts", group: "Agents",
		summary: "Check usage and select an agent account",
		about:   "Manage local agent profiles, usage limits and switching.",
		usage:   []string{"takt accounts [list | refresh] [--json]", "takt accounts manage [add PROVIDER | login|remove PROVIDER ID]", "takt accounts edit-instructions", "takt accounts add PROVIDER ID [--home PATH | --bin PATH]", "takt accounts use PROVIDER ID", "takt accounts auto PROVIDER on|off", "takt accounts skip-permissions AGENT on|off", "takt accounts rename PROVIDER ID NAME", "takt accounts order PROVIDER ID...", "takt accounts remove PROVIDER ID", "takt accounts record PROVIDER [ID]"},
		details: "New sessions use the selected profile. Takt does not restart conversations. Automatic switching is off by default and stays within a provider. Refresh asks the available usage sources for current limits. Record accepts a usage report on stdin. Rename changes the name an account is shown under; an Omarchy account also takes a new ID from it. Removing a Takt profile keeps its files. Removing an Omarchy account deletes its saved login after confirmation.",
		flags: func(fs *flag.FlagSet) {
			defineJSONFlag(fs)
			fs.String("home", "", "Use an agent profile directory")
			fs.String("bin", "", "Use an account-specific launcher")
		},
		options: []optionGroup{{"Output", []string{"json"}}, {"Adding an account", []string{"home PATH", "bin PATH"}}},
	},
	{
		name: "panel", group: "Agents",
		summary: "Show accounts or fleet activity",
		about:   "Open a terminal panel or manage Herdr extensions for this user.",
		usage:   []string{"takt panel [--demo] [--json] [accounts|fleet]", "takt panel install [desktop|tui]", "takt panel uninstall [desktop|tui]", "takt panel up|down MACHINE", "takt panel retry|dismiss EVENT"},
		details: "The terminal panel opens on Accounts by default. Change machine order and retry or dismiss machine events from any machine in the fleet. Installation and removal apply to both Herdr clients unless you name one. For remote sessions, run the panel where your agents run.",
		flags: func(fs *flag.FlagSet) {
			defineJSONFlag(fs)
			fs.Bool("demo", false, "Show synthetic data and disable account changes")
		},
		options: []optionGroup{{"Output", []string{"json", "demo"}}},
	},
	{
		name: "sessions", group: "Agents",
		summary: "List agent sessions and scratch folders on this machine",
		about:   "List live agent sessions and retained scratch folders on this machine.",
		details: "Reads local session markers without contacting a coordinator. Protection is checked against the live process. A retained folder may still contain unsaved work.",
		usage:   []string{"takt sessions [--json]"},
		flags:   func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options: []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "agent", group: "Agents", passthrough: true,
		summary:  "Start an agent session that jobs can't starve",
		about:    "Start a coding agent in a protected session.",
		details:  "On Linux, the session gets memory that jobs can't take, and a cap of its own, so one runaway session can't take the machine with it. When memory runs short, jobs stop first. macOS monitors the process tree and Windows uses a Job Object. Each session gets a scratch folder and the selected local account. With --herdr, it starts a kept terminal in Herdr Core. An interactive shell attaches to it. A script gets its address and can use hc wait.",
		examples: []string{"takt agent -- claude", "takt agent --mem-max 16G -- codex", "takt agent --herdr -- codex --no-daemon"},
		usage:    []string{"takt agent [options] -- COMMAND..."},
		flags:    func(fs *flag.FlagSet) { defineAgentFlags(fs) },
		options:  []optionGroup{{"The session", []string{"name NAME", "mem-high SIZE", "mem-max SIZE", "account ID", "resume-account ID", "herdr"}}},
	},
	{
		name: "protect", group: "Agents",
		summary: "Protect a running agent session from jobs",
		about:   "Protect the agent session that runs this command from jobs.",
		details: "On Linux, takt protect --self moves the calling session into a scope with memory that jobs can't take, capped like a session takt agent starts without --mem-high or --mem-max. On macOS and Windows it attaches a memory limit to a recognized agent process. For coverage from startup, use takt agent.",
		usage:   []string{"takt protect --self"},
		flags:   func(fs *flag.FlagSet) { defineProtectFlags(fs) },
		options: []optionGroup{{"Which session", []string{"self"}}},
	},
	{
		name: "gc", group: "Agents",
		summary: "Remove the scratch folders of agent sessions long over",
		about:   "Remove the scratch folders of agent sessions that are long over.",
		details: "takt agent and the Claude Code and Codex session hooks give each session a scratch folder ($TAKT_SCRATCH, in ~/.cache/takt/scratch, or in TAKT_SCRATCH_DIR when that is set) and the hooks turn away commands that would make a new folder under ~/.cache or /tmp instead. A folder goes three days after its session ended; each new session removes the ones past their time, and takt gc does it now." +
			"\n\nA folder holding a checkout with uncommitted changes, or with commits that are on no remote, is never removed: takt gc names it. Set TAKT_SCRATCH=off for a session without one." +
			"\n\nWith --worktrees, also check this repository's Claude Code agent worktrees. A worktree must be clean, unlocked, untouched for at least three days, and merged into the default branch. Its local branch stays in Git. With --cache, run the worker's age and disk-space policy on this machine's Takt project caches.",
		usage:   []string{"takt gc [--worktrees] [--cache] [--dry-run] [--json]"},
		flags:   func(fs *flag.FlagSet) { defineGCFlags(fs) },
		options: []optionGroup{{"What it does", []string{"worktrees", "cache", "dry-run", "quiet"}}, {"Output", []string{"json"}}},
	},
	{
		name: "hook", group: "Agents",
		summary: "The agents' hooks, and whether they run them",
		about:   "Takt's hooks: one moves heavy shell commands into Takt jobs, one protects each session as it starts.",
		details: "Claude Code, Codex and Hermes run takt hook pre-tool before each shell command and takt hook session-start when a session starts. On Linux, other supported agents use takt hook herdr-resume to report a conversation to Herdr Core.",
		usage:   []string{"takt hook check [--json]", "takt hook pre-tool", "takt hook session-start", "takt hook herdr-resume"},
	},
	{
		name: "hook check", group: "Agents",
		summary: "Say whether the agents here run Takt's hooks",
		about:   "Say whether the coding agents here run Takt's hooks.",
		details: "Check the command and session hooks for Claude Code, Codex and Hermes, including registered Claude Code and Codex profile directories. On Linux with hc installed, also check the Herdr recovery integrations. For Codex and Hermes, it also says whether the agent trusts them: Codex runs hooks only once you trust them in /hooks, and Hermes once you approve them in hermes chat. It exits 1 when an agent won't run them.",
		usage:   []string{"takt hook check [--json]"},
		flags:   func(fs *flag.FlagSet) { defineJSONFlag(fs) },
		options: []optionGroup{{"Output", []string{"json"}}},
	},
	{
		name: "hook pre-tool", group: "Agents", passthrough: true,
		summary: "The hook itself: agents run it before each shell command",
		about:   "The agents' hook: move heavy shell commands into Takt jobs.",
		details: "Claude Code, Codex and Hermes run it before each shell command, with the hook's JSON on stdin. When a command starts heavy work in the session, it rewrites the command to run that work as a Takt job (takt run --from-hook ...), or denies it with the takt run line to use instead." +
			"\n\nTAKT_HOOK=deny in the environment, or hook: deny in a project's takt.yml, makes it deny instead of rewriting. TAKT_HOOK_WRAPPERS, ~/.config/takt/hook-wrappers and /etc/takt/hook-wrappers list wrappers another hook puts in front of a command (rtk): the hook judges the command after one and runs it as a job under the wrapper's name. It always exits 0: anything it can't read runs as usual.",
		usage: []string{"takt hook pre-tool < EVENT.json"},
	},
	{
		name: "hook session-start", passthrough: true,
		summary: "The session hook: agents run it as each session starts",
		about:   "The agents' session hook: protect the session, and tell it about the fleet.",
		details: "Claude Code and Codex run it as each session starts, and Hermes before a session's first turn, with the hook's JSON on stdin. On Linux with systemd, macOS and Windows it checks protection as takt protect --self does. It tells the agent how many machines are ready and whether this project has an image. It gives the session its scratch folder (see takt gc). It always exits 0.",
		usage:   []string{"takt hook session-start < EVENT.json"},
	},

	{
		name: "hook herdr-resume", passthrough: true,
		summary: "Report an agent conversation to Herdr Core",
		about:   "Send a recovery command for a kept Linux terminal.",
		usage:   []string{"takt hook herdr-resume < EVENT.json"},
	},

	// Service
	{
		name: "drain", group: "Service",
		summary:  "Hold new jobs and let running ones finish, before a restart",
		about:    "Hold new jobs and let running ones finish, before a restart.",
		details:  "Until the coordinator restarts, no new job starts. Without a restart, it starts jobs again by itself after " + fmt.Sprintf("%d minutes", int(coord.DrainHold.Minutes())) + ". takt drain --cancel does it now.",
		examples: []string{"takt drain", "takt drain --cancel"},
		usage:    []string{"takt drain [--cancel]"},
		flags:    func(fs *flag.FlagSet) { defineDrainFlags(fs) },
		options:  []optionGroup{{"Undo", []string{"cancel"}}},
	},
	{
		name: "serve", group: "Service",
		summary: "Run the coordinator in the foreground",
		about:   "Run the coordinator in the foreground.",
		details: "Takt's service runs this. Run it yourself only where no service manager starts it, such as in a container.",
		usage:   []string{"takt serve [--web ADDRESS] [--link ADDRESS]"},
		flags:   func(fs *flag.FlagSet) { defineServeFlags(fs) },
		options: []optionGroup{{"Where it listens", []string{"web ADDRESS", "link ADDRESS"}}},
	},
	{
		name: "mcp", group: "Service",
		summary: "Run Takt's MCP server on stdio",
		about:   "Run Takt's MCP server on stdio.",
		details: "Coding agents start it themselves: installing Takt registers it with them.",
		usage:   []string{"takt mcp"},
	},

	// Plumbing: takt help --all lists these.
	{
		name: "help", summary: "Print help for takt or one of its commands",
		about: "Print help for takt or one of its commands.",
		usage: []string{"takt help [COMMAND]", "takt help --all", "takt help exit-codes"},
	},
	{
		name: "config", summary: "Older projects' settings",
		about: "Older projects' settings.",
		usage: []string{"takt config migrate"},
	},
	{
		name: "config migrate", summary: "Write takt.yml from this project's takt.toml",
		about: "Write takt.yml from this project's takt.toml, and leave takt.toml for you to delete.",
		usage: []string{"takt config migrate"},
	},
	{
		name: "submit", passthrough: true, summary: "takt run --detach's older name",
		about: "takt run --detach's older name, which scripts still use.",
		usage: []string{"takt submit [options] -- COMMAND..."},
		flags: func(fs *flag.FlagSet) { defineRunFlags(fs) },
	},
	{
		name: "machines", summary: "List the machines (takt status lists them too)",
		about: "List the machines, with what each still needs.",
		usage: []string{"takt machines"},
	},
	{
		name: "stop-using", summary: "takt machine set MACHINE --jobs off's older name",
		about: "takt machine set MACHINE --jobs off's older name.",
		usage: []string{"takt stop-using [MACHINE]"},
	},
	{
		name: "use-again", summary: "takt machine set MACHINE --jobs on's older name",
		about: "takt machine set MACHINE --jobs on's older name.",
		usage: []string{"takt use-again [MACHINE]"},
	},
	{
		name: "worker", passthrough: true, summary: "This machine's worker: its service and tools",
		about: "This machine's worker. Its service and Takt's tools run these commands.",
		usage: []string{"takt worker join|serve|...", "takt worker standalone --dir FOLDER [--url URL --pin PIN --token-file FILE]"},
	},
	{
		name: "system", passthrough: true, summary: "Install Takt for the whole machine (installers run it)",
		about: "Install Takt for the whole machine. The installers run it under sudo.",
		usage: []string{"sudo takt system install [options]", "sudo takt system update", "sudo takt system repair", "sudo takt system add-user NAME"},
	},
	{
		name: "agents", passthrough: true, summary: "Teach this person's coding agents (installers run it)",
		about: "Teach this person's coding agents to use Takt, or take that back. A machine-wide install runs it as each person.",
		usage: []string{"takt agents setup [--takt PROGRAM]", "takt agents remove"},
	},
	{
		name: "install-wizard", passthrough: true, summary: "The installer's questions (the one-line installers run it)",
		about: "The installer's questions. The one-line installers run it once takt is in place.",
		usage: []string{"takt install-wizard [options]"},
	},
	{
		name: "mcp-submit", passthrough: true, summary: "Hands an older MCP server's submits to this takt",
		about: "Hands the submits of an MCP server started before an update to the takt installed now.",
		usage: []string{"takt mcp-submit < REQUEST.json"},
	},
}
