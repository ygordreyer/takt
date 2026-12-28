---
layout: default
title: CLI
nav_order: 1
redirect_from:
  - /cli-and-mcp/
description: Every takt command as its help prints it, the codes takt exits with, and where Takt keeps its files.
---

<!-- Generated from cmd/takt/commands.go by: go run ./cmd/takt help --reference > docs/_reference/cli.md -->

# CLI

The CLI works on every machine in the fleet. On the coordinator's machine it talks to the coordinator over its local socket. Elsewhere it reaches the coordinator over TLS, with the machine's worker token.

`takt help COMMAND` and `takt COMMAND --help` print what this page says about a command. `-v` makes any command say more, the coordinator's own error details included.

When the coordinator runs another version of Takt than this `takt`, during an update, `takt` says so on stderr: once per process, and once a day per agent session.

```text
Takt runs your coding agents' builds and tests on every computer you own.

Jobs:
  run           Run a command as a job and wait for it
  wait          Wait for a job and print how it ended
  logs          Print or follow a job's log
  forward       Reach a running job's ports from this machine
  cancel        Cancel a job
  artifacts     Copy a finished job's files back
  status        Your jobs, the machines and the queue
  capabilities  What jobs can ask for, and where it runs

Machines:
  herdr         Set up Herdr to start agents with Takt
  join          Add a machine over SSH
  join-command  Print the line that adds a machine without SSH
  approve       Let a machine that asked join, or list those asking
  deny          Turn away a machine that asked to join
  machine       Change a machine: jobs, drain, auto-sleep, Interactive, VMs
  fleet         Show or change the settings of the whole fleet
  sleep         Put a machine to sleep now
  wake          Wake a machine now
  remove        Remove a machine from the fleet

Setup:
  init          Set up this project: say how Takt runs it, write takt.yml
  doctor        Check this machine, its agents and this project
  setup         Make this machine the coordinator
  skill         Install, check or remove Takt's skill for your agents
  version       Print Takt's version and the coordinator's
  uninstall     Remove Takt from this machine

Agents:
  accounts      Check usage and select an agent account
  panel         Show accounts or fleet activity
  sessions      List agent sessions and scratch folders on this machine
  agent         Start an agent session that jobs can't starve
  protect       Protect a running agent session from jobs
  gc            Remove the scratch folders of agent sessions long over
  hook          The agents' hooks, and whether they run them

Service:
  drain         Hold new jobs and let running ones finish, before a restart
  serve         Run the coordinator in the foreground
  mcp           Run Takt's MCP server on stdio

Run takt help COMMAND for details, or takt help --all for every command.
Docs: https://takt.now
```

## Jobs

### takt run

Run a command as a Takt job and wait for it.

Takt ships your Git working tree, including uncommitted changes. Portable jobs use the project image or an offline Linux MXC sandbox. macOS and Windows jobs use MXC or a VM. Local execution requires --here. The job's output, its error output included, goes to stdout as the job wrote it. What Takt says, such as an image it builds, and what the project's prepare step prints go to stderr. When the job ends, takt run prints what it used and exits with the command's exit code. When the job waits on something only a person can change, such as a machine with Run jobs here off, and nothing prints to a terminal, it stops waiting after 30 seconds: it says why and exits 75, and the job stays queued. A job with --rerun before-start or never is taken out of the queue instead, so exit 75 means it never started and never will; if Takt can't confirm that, it exits 76. For such a job Ctrl+C and SIGTERM say whether it had started.

The job's ID comes first, on stderr: "takt: job ID queued". takt wait ID waits for it from anywhere. With --detach, takt run prints "ID STATE" on stdout and returns at once.

A single word that names a job in the project's takt.yml runs that job. Anything else runs as a command.

If the session that ran takt run goes away, Takt cancels its job; from another computer that takes a minute, and with --rerun always (the default) a job that already runs finishes. While that computer sleeps or is off the network its jobs go on, for 30 minutes unless takt fleet set --caller-lease says otherwise. A --detach job keeps running on its own.

A coordinator that restarts or is away for some minutes changes nothing: takt run waits. After 30 minutes without an answer (TAKT_COORDINATOR_GONE_AFTER=2h in the environment sets another time) it stops waiting and exits 76. The job may have run or may still run, and takt wait has its result once the coordinator is back.

If no coordinator answers, the job runs in your checkout under its memory cap, and says so. A job for another machine or operating system stops with an error. A refusal always stops the job.

Inside a Takt job, takt run runs its command in that job, under its limits, unless it asks for something that job may lack (a --feature, --here, --detach and the like).

```text
Examples:
  takt run --name "api: tests" -- go test ./...
  takt run --name "ios: tests" --feature xcode -- xcodebuild test
  takt run --detach --group pr-88 -- npm run lint
  takt run test                 # the job called test in takt.yml

Usage:
  takt run [options] -- COMMAND...
  takt run [options] JOB

What the job needs:
  --name NAME         Name the job, for its history, sizing and the
                      dashboard
  --mem SIZE          Memory estimate such as 512M or 4G. Takt learns
                      reservations from past runs and starts at 2G for a new
                      name. The enforced limit can be higher
  --cores N           Cores to reserve: a share, not a cap. Learned from its
                      past runs; 1 for a new name
  --gpu-mem MB        GPU memory it needs, in MB (without it: what its past
                      runs used)
  --feature LIST      What it needs, comma-separated: darwin, windows
                      (windows-vm for a fresh Windows VM, windows-native for
                      a Windows machine of the fleet), xcode, ios-simulator,
                      browser, arm64, amd64, or a GPU capability (cuda,
                      nvenc, vaapi, vulkan, opengl, rocm, metal), or
                      tool:NAME for a machine that has the program NAME,
                      like tool:ffmpeg. Never a machine
  --isolation MODE    Execution policy: auto (default), isolated (project
                      container or VM), native (trusted host), sandbox (MXC)
  --priority CLASS    P0 landing, P1 checks (the default), P2 explore, P3
                      idle. A P2 or P3 job that waits 30 minutes moves up
                      one class
  --timeout SECONDS   Stop it after this many seconds (default 3600)
  --rerun POLICY      When Takt may run it again after its machine failed,
                      slept or went away: always, before-start (only when
                      nothing of it ran yet) or never. Without it, the
                      fleet's default (takt fleet), which starts as always
  --label NAME        What it is, such as work or personal (repeatable).
                      Only machines that accept every label get anything of
                      it: its files, its history, its log
  --seat NAME=N       Hold this seat while anything of the job runs, as name
                      or name=count (repeatable). Seats are things the fleet
                      has a counted number of, such as a licence (takt fleet
                      set --seats); the job waits until enough are free

Where it runs:
  --here              Run on this machine, in your checkout as it is. Only
                      for this machine's running services (a dev server, the
                      local database, a browser against the local app) or
                      attached devices. Uses the worker environment and a
                      rebuilt PATH, plus this session's display and bus.
                      Pass shell variables with --env
  --cwd DIR           Run from this directory instead of the current one
  --with DIR          Build against another local git repository,
                      uncommitted changes included, placed beside the job's
                      checkout as it sits here. Repeatable

What it takes and brings back:
  --env NAME[=VALUE]  Pass NAME, or NAME=VALUE, to the job. Repeatable.
                      Secrets go in takt.yml
  --artifact PATH     Copy a file, folder or glob back after the job, passed
                      or failed. Repeatable. A failed job also brings back
                      up to 10 screenshots its log names under
                      tmp/screenshots/ or tmp/capybara/
  --forward PORT      Reach a port the job opens on 127.0.0.1 of this
                      machine, while it runs: PORT, or LOCAL:PORT for
                      another port here. Repeatable. Only this machine
                      reaches it, and only for a native job

Alongside other jobs:
  --group ID          Share a group ID with related jobs: when one fails,
                      Takt cancels the others
  --no-cache          Run afresh: join no identical running job, and run a
                      project's Windows setup again even if it failed

Waiting:
  --detach            Queue it, print its ID and state on stdout, and return
  --json              With --detach: print the job as JSON instead
  -q                  With --detach: print only its ID

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt wait

Wait for a job and print how it ended.

takt wait prints one line: the job's ID, its state, its exit code and what it used. It brings back the job's artifacts, then exits with the job's exit code. When the job waits on something only a person can change, such as a machine with Run jobs here off, and nothing prints to a terminal, it stops waiting after 30 seconds: it says why and exits 75, and the job stays queued.

Use it for a job started with takt run --detach, or one whose takt run you lost. It waits through a coordinator restart, and ends with exit code 76 once the coordinator hasn't answered for 30 minutes, as takt run does. TAKT_COORDINATOR_GONE_AFTER=2h in the environment sets another time.

```text
Examples:
  takt wait 20261203-142210-8c1f3a2e
  takt wait --json 20261203-142210-8c1f3a2e

Usage:
  takt wait [--json] ID

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt logs

Print a job's log, follow it, or wait for a line in it.

Plain takt logs prints the log so far: the job's output on stdout, and what Takt said of it on stderr. --follow prints it as the job writes it and exits with the job's code when it ends.

--until waits for a line partway through a running job, such as a dev server's ready line. It prints the first line that matches and exits 0, while the job runs on. If the job ends first, it says how the job ended, prints the end of its log, and exits 1. Use it instead of a loop of takt logs and sleep.

```text
Examples:
  takt logs 20261203-142210-8c1f3a2e
  takt logs 20261203-142210-8c1f3a2e -f
  takt logs 20261203-142210-8c1f3a2e --until 'Listening on'

Usage:
  takt logs ID [--follow] [--until REGEX]

How much:
  --follow            Print the log as the job writes it, and exit with the
                      job's code when it ends. -f for short
  --until REGEX       Wait until a line matches this regular expression,
                      print it, and exit 0. Exits 1 if the job ends first

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt forward

Reach the ports a job listens on at 127.0.0.1 of this machine.

It waits until the job listens, prints where each port is here, and runs until the job ends or you stop it. Give ports to pick them, or none for those takt run --forward named, else every port the job listens on. When a port is taken here, it uses the next free one and says so. LOCAL:PORT picks the port here.

The connection goes through the coordinator over the links that are there already, so the job's machine opens no port. An open connection waits out a network drop or a coordinator restart of up to 10 minutes; a restart of the worker's Takt ends it. Only the machine that submitted the job reaches its ports, and any program on that machine can. It works for native jobs, not for jobs in containers or VMs.

```text
Examples:
  takt forward 20261203-142210-8c1f3a2e
  takt forward 20261203-142210-8c1f3a2e 3000 15432:5432

Usage:
  takt forward ID [PORT | LOCAL:PORT]...

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt cancel

Cancel a job.

A queued job leaves the queue. A running one gets TERM, then KILL 10 seconds later.

With --if-queued it cancels only a job that waits in the queue, and leaves one alone that a machine has already, whether its command began or not. Exit 0 says it is out of the queue and won't run; asked again, it says so again. Exit 76 says it was left alone or was over, 3 that there is no such job, and 4 that no coordinator answered within 30 seconds: the job may be out of the queue all the same, so ask again.

A job with --rerun before-start or never that --if-queued cancelled has not run at all. One with --rerun always may be back in the queue after a run that its machine cut short.

A takt without this option exits 2 and cancels nothing.

```text
Usage:
  takt cancel [--if-queued] ID

Which:
  --if-queued         Only while it waits in the queue

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt artifacts

Copy a finished job's --artifact files into its checkout.

takt run and takt wait do this by themselves. Use takt artifacts for a job whose run you lost.

```text
Usage:
  takt artifacts ID

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt status

Show your jobs, the machines and the queue.

Your own jobs come first: those running and queued, and the last five that ended, from this checkout or, with TAKT_SESSION set, from this agent session. Then each machine, with the cores and memory its jobs have booked. Then everyone else's queue, most urgent first, by name and project, never by command line.

-v adds the full reason each job waits, every queued job, and the fleet's statistics. --json prints the whole status for programs.

```text
Examples:
  takt status
  takt status -v
  takt status --json

Usage:
  takt status [-v] [--json]

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt capabilities

Show what jobs can ask for, and which machines can run it.

For each feature a job can name, takt capabilities lists the machines that have it, and for those that could but don't, what they lack and the command that changes it.

```text
Usage:
  takt capabilities [--json]

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

## Machines

### takt herdr

Start protected agent terminals with personal scratch folders.

```text
Usage:
  takt herdr setup

Commands:
  takt herdr setup  Prepare the existing Herdr agent launchers

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt herdr setup

Enable agent sessions in Herdr TUI and Core for this user.

Run on the agent host. This installs launchers for new shells and Herdr Core login environments, checks registered profiles and installs recovery hooks for supported agents on Linux. Run it again after adding an agent or profile. Existing menu entries keep their names and shortcuts.

```text
Usage:
  takt herdr setup

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt join

Add a machine to the fleet over SSH, in one step.

Run it on the coordinator's machine. takt join uses your own SSH config and keys. It checks that the host can reach the coordinator, trying each address the coordinator answers at, installs Takt there with a join token already approved, and waits until the machine is online.

Without SSH, run takt join-command and paste its line on the other machine.

```text
Examples:
  takt join build-box
  takt join vps-1 --tunnel
  takt join laptop --host laptop.tailnet.example --not-used

Usage:
  takt join HOST [options]

The machine:
  --name NAME         The machine's name in the fleet (default: the host's
                      short name)
  --not-used          Join it with Run jobs here off: Takt sends it no fleet
                      job until you turn that on
  --no-agents         Don't install Takt's skill and MCP server for the
                      coding agents there
  --user              Install Takt there for your login alone, with no
                      administrator
  --whole-machine     On a Mac: install for the whole machine, from boot,
                      for Linux container jobs only

How it reaches the coordinator:
  --host ADDRESS      The coordinator address the host dials: a tailnet
                      name, or a public or tunnel address
  --tunnel            Join it through a reverse SSH tunnel this coordinator
                      keeps open, for a host that can't reach it
  --tunnel-port PORT  The port the tunnel listens on, on the host's
                      127.0.0.1 (default 7743)

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt join-command

Print the line that joins another machine to this fleet.

Paste the line on the other machine as it is. It works once: the machine that joins with it gets a credential of its own, and the line's token stops working. A machine can't join under the name of a machine that is in the fleet. To put a machine back after it was wiped or replaced, keeping its name and settings, print its line with --replace NAME; or takt remove NAME first, and it joins as a new machine. It names the coordinator by its IP address, which needs nothing on the other machine, and the worker also tries the coordinator's other addresses, its .local and tailnet names among them. takt join-command also prints a join code for the one-line installer, which asks for one.

```text
Usage:
  takt join-command [--windows] [--not-used] [--host ADDRESS] [--replace MACHINE]

The line:
  --windows           Print only the Windows (PowerShell) line, on stdout
  --not-used          Join the machine with Run jobs here off: Takt sends it
                      no fleet job until you turn that on
  --host ADDRESS      The coordinator address the machine fetches the
                      installer from and dials first, such as a tailnet name
  --replace MACHINE   Join the machine as `MACHINE`, in place of the machine
                      in the fleet by that name, which stops being part of
                      it

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt approve

Let a machine that asked to join the fleet in.

A machine running the installer asks to join with a short code, shown on both machines. Approve it only if the codes match. Requests expire after 15 minutes. With no code, takt approve lists the machines asking.

```text
Examples:
  takt approve
  takt approve K7P-4QX

Usage:
  takt approve [--json]
  takt approve CODE

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt deny

Turn away a machine that asked to join the fleet.

```text
Usage:
  takt deny CODE

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt machine

Change how Takt uses a machine.

Any machine in the fleet can change any machine's settings. A machine that isn't trusted can change only its own, and can't make itself trusted.

```text
Usage:
  takt machine set MACHINE OPTION on|off...
  takt machine set MACHINE OPTION VALUE...
  takt machine drain MACHINE [--remove | --cancel]
  takt machine check MACHINE

Commands:
  takt machine set                Turn jobs, auto-sleep, Interactive or VMs on or off
  takt machine drain              Let a machine's running jobs finish, and send it no new one
  takt machine check              Read a machine's power settings again
  takt machine setup-interactive  Let Interactive mode slow container jobs too (Linux, once, as root)

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt machine set

Change a machine's settings.

Most options take on or off. --auto-sleep-after, --interactive-cores and --interactive-mem take a value, or default for Takt's own, and stay set while their switch is off. On a joined machine, takt machine set --jobs on|off with no machine changes that machine. --trusted says whether commands on a machine may send jobs to the others and change the fleet. A machine that isn't trusted can't make itself trusted.

```text
Examples:
  takt machine set mac-mini --interactive on
  takt machine set mac-mini --interactive-cores 4 --interactive-mem 8G
  takt machine set build-box --jobs off
  takt machine set build-box --windows on --auto-sleep on
  takt machine set build-box --auto-sleep-after 30m
  takt machine set guest-laptop --trusted off
  takt machine set home-server --accept-labels personal
  takt machine set build-box --seat-lock 'unity=~/unity.lock'
  takt machine set burst-1 --wake-command 'gcloud compute instances start burst-1 --zone europe-west4-a' --sleep-command 'gcloud compute instances stop burst-1 --zone europe-west4-a'

Usage:
  takt machine set MACHINE OPTION on|off...
  takt machine set MACHINE OPTION VALUE...

Overflow workers:
  --wake-command COMMAND
                      Coordinator command to start an overflow worker (set
                      both commands, or clear both with empty strings)
  --sleep-command COMMAND
                      Coordinator command to stop the worker when idle

How Takt uses it:
  --jobs on|off       Run jobs there, or nothing (its running jobs go back
                      to the queue)
  --auto-sleep on|off
                      Sleep it when idle (after 10 minutes unless
                      --auto-sleep-after says otherwise), and wake it when
                      queued work needs it
  --auto-sleep-after TIME
                      How long it stays idle before auto-sleep puts it to
                      sleep, such as 5m or 1h, from 1m to 24h (default: 10m)
  --interactive on|off
                      Someone uses it: Takt keeps cores and memory free for
                      them, and runs jobs at the lowest priority
  --interactive-cores N
                      How many cores Interactive mode keeps free, from 1 to
                      all but one (default: 2, or 1 on a machine with 4 or
                      fewer)
  --interactive-mem SIZE
                      How much memory Interactive mode keeps free, such as
                      8G, from 1G to all but 1G (default: 4G)
  --accept-labels LIST
                      Take only jobs whose every label is in this
                      comma-separated list, and never a job without a label.
                      Nothing of another job reaches the machine. An empty
                      value takes every job. Jobs running there finish
  --seat-lock SEAT=FOLDER
                      Share a seat there with programs outside Takt, as
                      'seat=folder' (repeatable). A job that holds the seat
                      starts only once it has made that folder, and waits
                      while somebody else has it. ~ is the home folder of
                      the account its worker runs as, so quote it. A worker
                      started with another home folder needs the whole path.
                      'seat=' takes the lock away again

What it may ask of the fleet:
  --trusted on|off    Trust commands on it with the rest of the fleet. On by
                      default. When off, its jobs automatically stay on that
                      machine with the requested isolation, no --here flag
                      needed. Commands there can still read status and wait
                      on their own jobs, but can't cancel others' jobs,
                      sleep and wake other machines, change their settings,
                      or add and remove machines. Any trusted machine
                      changes it for any machine; one that isn't trusted
                      can't make itself trusted

What it runs in VMs:
  --windows on|off    Run Windows jobs there in VMs (x86_64 Linux with KVM,
                      or Windows). Off by default. Off deletes its Windows
                      image
  --macos native|on|off
                      Use host tools (native), enable the optional Xcode VM
                      alongside MXC (on, about 71 GB), or disable shipped
                      macOS jobs (off)
  --linux-vm on|off   Enable a Linux VM for containers on Mac or Windows
                      (off by default)

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt machine drain

Let a machine's running jobs finish, and send it no new one.

Unlike takt machine set MACHINE --jobs off, which sends its running jobs back to the queue, a drain lets them finish. With --remove, Takt removes the machine from the fleet once they have, as takt remove does. takt machine drain MACHINE --cancel, or --jobs on, lets it take jobs again.

```text
Examples:
  takt machine drain build-box
  takt machine drain build-box --remove
  takt machine drain build-box --cancel

Usage:
  takt machine drain MACHINE [--remove | --cancel]

The drain:
  --remove            Remove it from the fleet once its running jobs end, as
                      takt remove does
  --cancel            Stop draining it: it takes jobs again

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt machine check

Read a machine's power settings again, and say whether it can auto-sleep.

```text
Usage:
  takt machine check MACHINE

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt machine setup-interactive

Let Interactive mode slow down container jobs too.

Run it once, as root, on Linux. Container jobs then start in Takt's own slice, and the worker's user may set its weights.

```text
Usage:
  sudo takt machine setup-interactive [--user USER]

Who:
  --user USER         The user Takt's worker runs as (default: the user who
                      ran sudo)

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt fleet

Show the settings that hold for the whole fleet.

```text
Usage:
  takt fleet [--json]
  takt fleet set OPTION VALUE...
  takt fleet free-seat JOB

Commands:
  takt fleet set        Change the settings of the whole fleet
  takt fleet free-seat  Give back the seat of a job whose machine can't

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt fleet set

Change the settings that hold for the whole fleet.

Only a trusted machine can change them. An empty value goes back to Takt's own.

```text
Examples:
  takt fleet set --rerun-default before-start
  takt fleet set --seats unity=1,test-phone=2
  takt fleet set --memory-policy held
  takt fleet set --unknown-mem 16G --light-families 'terraform,npm run lint'

Usage:
  takt fleet set OPTION VALUE...

Jobs:
  --rerun-default POLICY
                      The rerun policy of jobs that set none: always,
                      before-start or never. An empty value goes back to
                      always. Jobs already submitted keep theirs
  --start-limit TIME  How long a job's command may take to start once its
                      files are on the machine (30s). Past it the job goes
                      to another machine that can take it. off lets it wait
                      there
  --caller-lease TIME
                      How long a job goes on while the computer its takt run
                      is on sleeps or is off the network (30m). An empty
                      value goes back to that. A takt run that ended while
                      its computer is there takes its job along after 60
                      seconds
  --seats LIST        Every seat the fleet has, as name=count separated by
                      commas. This replaces the list; an empty value has
                      none

Memory:
  --memory-policy POLICY
                      measured (Takt's own): running jobs count by what they
                      use. held: each is promised its memory until it exits,
                      so one that sits idle and then grows still has its
                      room
  --unknown-mem SIZE  Held: what a command nobody has seen run is promised
                      (32G)
  --light-mem SIZE    Held: the same for a light family, such as a linter or
                      a test runner on a few files (4G)
  --heavy-mem SIZE    Held: the same for a heavy family, such as a compiler
                      or an image build (32G)
  --native-limit SIZE
                      Held: the least memory at which a native macOS or
                      Windows job is stopped, however little it was promised
                      (24G)
  --safety-mem SIZE   Held: the memory jobs always leave free on a computer,
                      beside what its programs use (4G, or a quarter of a
                      small computer's)
  --light-families LIST
                      Held: more programs that are light, comma-separated,
                      such as 'terraform,npm run lint'
  --heavy-families LIST
                      Held: more programs that are heavy

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt fleet free-seat

Give back the seats of a job that is over, without proof that nothing of it still runs.

Takt frees a seat by itself once the job's machine proves that none of its processes is left. A machine that is gone for good never will. Make sure nothing of the job runs there before you use this: two copies of what the seat stands for may run at once.

```text
Usage:
  takt fleet free-seat JOB

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt sleep

Put a machine to sleep now.

takt wake MACHINE brings it back. So does queued work that needs it, when auto-sleep is on.

```text
Usage:
  takt sleep MACHINE

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt wake

Wake a sleeping machine now.

Takt sends the machine a Wake-on-LAN packet and waits for its worker to come back.

```text
Usage:
  takt wake MACHINE

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt remove

Remove a machine from the fleet.

takt remove revokes the machine, cancels its jobs and closes its tunnel. Its worker uninstalls itself when it next connects, and takt remove says what that leaves behind.

```text
Usage:
  takt remove MACHINE

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

## Setup

### takt init

Say how Takt runs this project, and write a takt.yml if it has none.

takt init looks for the project's image: a .devcontainer or a Dockerfile. Without one, portable jobs require an offline Linux MXC sandbox. The takt.yml it writes is all comments, to fill in.

It also offers the repository's own Takt files for agents: a pointer to Takt's skill in .claude/skills/takt and a short Takt section in AGENTS.md, so teammates and cloud agents learn Takt from the repository. In a terminal it asks first; --agents adds them without asking, and --no-agents leaves them out. It is safe to run again.

```text
Usage:
  takt init [--agents | --no-agents]

Files for agents:
  --agents            Add or update the repository's Takt files for agents
                      without asking
  --no-agents         Don't add or offer the repository's Takt files for
                      agents

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt doctor

Check this machine, its coding agents and this project.

takt doctor checks that this takt matches the coordinator, that this machine's worker is connected and ready, that each coding agent has Takt's skill, MCP server and hooks (as takt skill status reports them), and that this project has an image. Each problem comes with the command that fixes it.

With --mxc it unpacks the bundled helper into the local cache and runs the isolation probe in a temporary workspace. Default checks only read. It exits 1 when it finds a problem. What comes by itself, such as a VM image still downloading, shows as getting ready (…) and isn't one.

```text
Usage:
  takt doctor [--mxc] [--json]

Checks:
  --mxc               Only test MXC isolation under the current account,
                      without contacting the coordinator

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt setup

Set up this machine as a fleet's coordinator.

takt setup installs the coordinator, this machine's worker, Takt's slices on Linux, and protection and scratch for supported agents in your login shell. It also installs skills, hooks and MCP servers where supported. The installer runs it for you.

By default Takt runs for the whole machine, from boot, as an account of its own: sudo asks once. --user sets it up for you alone. On a Mac it sets Takt up for you by default, because macOS VMs run only from a login. On a Mac set up for the whole machine, sudo takt setup --user moves Takt back to you, keeping its worker, settings and caches.

On a machine whose worker belongs to another fleet, takt setup moves that worker to the machine-wide install and runs no coordinator here, unless you pass --coordinator.

Other machines join with takt join HOST, or by running the installer there.

```text
Usage:
  takt setup [options]

Who it runs for:
  --user              Set Takt up for you alone, with no administrator. It
                      runs while you are logged in
  --whole-machine     On a Mac: set Takt up for the whole machine, from
                      boot, for Linux container jobs only
  --coordinator       Run a coordinator here even though this machine's
                      worker belongs to another fleet
  --no-agents         Don't install Takt's skill and MCP server for this
                      machine's coding agents

Before changing anything:
  --dry-run           Say what takt setup would set up here, and change
                      nothing

Where it keeps things:
  --cache DIR         For the whole machine: keep Takt's cache (images,
                      build caches, VM images) in this folder

Moving from a per-user install:
  --wait DURATION     How long the move waits for jobs running in your
                      per-user install to finish
  --running WHAT      Jobs still running in your per-user install after
                      --wait: requeue (stop them, they run again after the
                      move), leave (they run on outside Takt), or wait
                      (longer); asked on a terminal, else requeue
  --copy-cache        Copy your per-user install's cache when it can be
                      neither moved nor copied by reflinks (another file
                      system), without asking

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt skill

Install, check or remove Takt's skill, MCP server and hooks for your coding agents.

```text
Usage:
  takt skill install [options]
  takt skill status [--json]
  takt skill remove
  takt skill print

Commands:
  takt skill install  Write the skill for your agents, with its MCP server and hooks
  takt skill status   Say what Takt set up for each agent, and what fixes the rest
  takt skill remove   Remove Takt's skill, MCP server and hooks from your agents
  takt skill print    Print the skill this takt carries

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt skill install

Write Takt's skill for your coding agents, register its MCP server, and add their hooks.

takt skill install writes the skill this takt carries, registers Takt's MCP server, and adds Takt's hooks to Claude Code's ~/.claude/settings.json and Codex's ~/.codex/hooks.json when they are installed. Codex runs the hooks once you trust them in /hooks. It is safe to run again. Start a new agent session afterwards: open ones don't see the change.

```text
Usage:
  takt skill install [--agents LIST] [--no-mcp] [--no-hook]

What it installs:
  --agents LIST       Comma-separated: claude, codex, cursor, antigravity,
                      agents (the shared ~/.agents folder), or all (every
                      one found here, the default)
  --no-mcp            Leave out Takt's MCP server
  --no-hook           Leave out Takt's hooks: the one that moves heavy shell
                      commands into Takt jobs, and the one that protects
                      each session as it starts

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt skill status

Say, for each coding agent, the state of Takt's skill, MCP server and hooks.

For each coding agent Takt knows, takt skill status says whether it is found here and the state of Takt's skill, MCP server and hooks for it, then the command that fixes what isn't set up. In a repository, it reports the repository's own Takt files too (takt init --agents).

It only reads. It exits 1 when something needs fixing.

```text
Usage:
  takt skill status [--json]

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt skill remove

Remove Takt's skill, MCP server and hooks from every coding agent here.

A skill, hook or MCP server you added yourself stays. takt skill install adds Takt's again.

```text
Usage:
  takt skill remove

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt skill print

Print the skill this takt carries.

```text
Usage:
  takt skill print

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt version

Print this takt's version, and the coordinator's.

In a terminal, takt version prints its version, the date of its commit, and the version the coordinator runs. Piped, it prints only its own version, for scripts. --json prints everything.

```text
Usage:
  takt version [--json]
  takt --version

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt uninstall

Remove Takt from this machine.

takt uninstall removes Takt's services, files and program, and what it added for your coding agents. On a worker of another machine's coordinator it tells that coordinator to forget this machine, or, when it can't reach it, prints the takt remove line to run there.

```text
Usage:
  takt uninstall [--keep-account | --remove-account]

The takt account:
  --keep-account      Keep the takt account (Takt set up for the whole
                      machine)
  --remove-account    Remove the takt account without asking (Takt set up
                      for the whole machine)

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

## Agents

### takt accounts

Manage local agent profiles, usage limits and switching.

New sessions use the selected profile. Takt does not restart conversations. Automatic switching is off by default and stays within a provider. Refresh asks the available usage sources for current limits. Record accepts a usage report on stdin. Rename changes the name an account is shown under; an Omarchy account also takes a new ID from it. Removing a Takt profile keeps its files. Removing an Omarchy account deletes its saved login after confirmation.

```text
Usage:
  takt accounts [list | refresh] [--json]
  takt accounts manage [add PROVIDER | login|remove PROVIDER ID]
  takt accounts edit-instructions
  takt accounts add PROVIDER ID [--home PATH | --bin PATH]
  takt accounts use PROVIDER ID
  takt accounts auto PROVIDER on|off
  takt accounts skip-permissions AGENT on|off
  takt accounts rename PROVIDER ID NAME
  takt accounts order PROVIDER ID...
  takt accounts remove PROVIDER ID
  takt accounts record PROVIDER [ID]

Output:
  --json              Print JSON instead, which is stable to parse

Adding an account:
  --home PATH         Use an agent profile directory
  --bin PATH          Use an account-specific launcher

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt panel

Open a terminal panel or manage Herdr extensions for this user.

The terminal panel opens on Accounts by default. Change machine order and retry or dismiss machine events from any machine in the fleet. Installation and removal apply to both Herdr clients unless you name one. For remote sessions, run the panel where your agents run.

```text
Usage:
  takt panel [--demo] [--json] [accounts|fleet]
  takt panel install [desktop|tui]
  takt panel uninstall [desktop|tui]
  takt panel up|down MACHINE
  takt panel retry|dismiss EVENT

Output:
  --json              Print JSON instead, which is stable to parse
  --demo              Show synthetic data and disable account changes

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt sessions

List live agent sessions and retained scratch folders on this machine.

Reads local session markers without contacting a coordinator. Protection is checked against the live process. A retained folder may still contain unsaved work.

```text
Usage:
  takt sessions [--json]

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt agent

Start a coding agent in a protected session.

On Linux, the session gets memory that jobs can't take, and a cap of its own, so one runaway session can't take the machine with it. When memory runs short, jobs stop first. macOS monitors the process tree and Windows uses a Job Object. Each session gets a scratch folder and the selected local account. With --herdr, it starts a kept terminal in Herdr Core. An interactive shell attaches to it. A script gets its address and can use hc wait.

```text
Examples:
  takt agent -- claude
  takt agent --mem-max 16G -- codex
  takt agent --herdr -- codex --no-daemon

Usage:
  takt agent [options] -- COMMAND...

The session:
  --name NAME         Name its scope (default: the command's name)
  --mem-high SIZE     On Linux, slow the session down above this much
                      memory, such as 12G (default: a fifth of the machine's
                      memory, at least 4G)
  --mem-max SIZE      Cap the session at this much memory, such as 16G
                      (default: a quarter of it, at least 2G more)
  --account ID        Use this account for this session without changing the
                      default
  --resume-account ID
                      Keep this conversation’s account unless the active
                      account shares its history
  --herdr             Start a kept Herdr Core terminal and attach when
                      interactive

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt protect

Protect the agent session that runs this command from jobs.

On Linux, takt protect --self moves the calling session into a scope with memory that jobs can't take, capped like a session takt agent starts without --mem-high or --mem-max. On macOS and Windows it attaches a memory limit to a recognized agent process. For coverage from startup, use takt agent.

```text
Usage:
  takt protect --self

Which session:
  --self              Protect the agent session that runs this command

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt gc

Remove the scratch folders of agent sessions that are long over.

takt agent and the Claude Code and Codex session hooks give each session a scratch folder ($TAKT_SCRATCH, in ~/.cache/takt/scratch, or in TAKT_SCRATCH_DIR when that is set) and the hooks turn away commands that would make a new folder under ~/.cache or /tmp instead. A folder goes three days after its session ended; each new session removes the ones past their time, and takt gc does it now.

A folder holding a checkout with uncommitted changes, or with commits that are on no remote, is never removed: takt gc names it. Set TAKT_SCRATCH=off for a session without one.

With --worktrees, also check this repository's Claude Code agent worktrees. A worktree must be clean, unlocked, untouched for at least three days, and merged into the default branch. Its local branch stays in Git. With --cache, run the worker's age and disk-space policy on this machine's Takt project caches.

```text
Usage:
  takt gc [--worktrees] [--cache] [--dry-run] [--json]

What it does:
  --worktrees         Also remove finished Claude Code agent worktrees in
                      this repository
  --cache             Also clean this machine's unused Takt project caches
  --dry-run           Say what would go, and remove nothing
  --quiet             Print nothing

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt hook

Takt's hooks: one moves heavy shell commands into Takt jobs, one protects each session as it starts.

Claude Code, Codex and Hermes run takt hook pre-tool before each shell command and takt hook session-start when a session starts. On Linux, other supported agents use takt hook herdr-resume to report a conversation to Herdr Core.

```text
Usage:
  takt hook check [--json]
  takt hook pre-tool
  takt hook session-start
  takt hook herdr-resume

Commands:
  takt hook check          Say whether the agents here run Takt's hooks
  takt hook pre-tool       The hook itself: agents run it before each shell command
  takt hook session-start  The session hook: agents run it as each session starts
  takt hook herdr-resume   Report an agent conversation to Herdr Core

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt hook check

Say whether the coding agents here run Takt's hooks.

Check the command and session hooks for Claude Code, Codex and Hermes, including registered Claude Code and Codex profile directories. On Linux with hc installed, also check the Herdr recovery integrations. For Codex and Hermes, it also says whether the agent trusts them: Codex runs hooks only once you trust them in /hooks, and Hermes once you approve them in hermes chat. It exits 1 when an agent won't run them.

```text
Usage:
  takt hook check [--json]

Output:
  --json              Print JSON instead, which is stable to parse

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt hook pre-tool

The agents' hook: move heavy shell commands into Takt jobs.

Claude Code, Codex and Hermes run it before each shell command, with the hook's JSON on stdin. When a command starts heavy work in the session, it rewrites the command to run that work as a Takt job (takt run --from-hook ...), or denies it with the takt run line to use instead.

TAKT_HOOK=deny in the environment, or hook: deny in a project's takt.yml, makes it deny instead of rewriting. TAKT_HOOK_WRAPPERS, ~/.config/takt/hook-wrappers and /etc/takt/hook-wrappers list wrappers another hook puts in front of a command (rtk): the hook judges the command after one and runs it as a job under the wrapper's name. It always exits 0: anything it can't read runs as usual.

```text
Usage:
  takt hook pre-tool < EVENT.json

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt hook session-start

The agents' session hook: protect the session, and tell it about the fleet.

Claude Code and Codex run it as each session starts, and Hermes before a session's first turn, with the hook's JSON on stdin. On Linux with systemd, macOS and Windows it checks protection as takt protect --self does. It tells the agent how many machines are ready and whether this project has an image. It gives the session its scratch folder (see takt gc). It always exits 0.

```text
Usage:
  takt hook session-start < EVENT.json

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt hook herdr-resume

Send a recovery command for a kept Linux terminal.

```text
Usage:
  takt hook herdr-resume < EVENT.json

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

## Service

### takt drain

Hold new jobs and let running ones finish, before a restart.

Until the coordinator restarts, no new job starts. Without a restart, it starts jobs again by itself after 10 minutes. takt drain --cancel does it now.

```text
Examples:
  takt drain
  takt drain --cancel

Usage:
  takt drain [--cancel]

Undo:
  --cancel            Start jobs again now

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt serve

Run the coordinator in the foreground.

Takt's service runs this. Run it yourself only where no service manager starts it, such as in a container.

```text
Usage:
  takt serve [--web ADDRESS] [--link ADDRESS]

Where it listens:
  --web ADDRESS       Serve the dashboard on this address. Empty turns it
                      off; 0.0.0.0:7742 shares it
  --link ADDRESS      Let workers dial in, and fetch the installer, on this
                      address. Empty turns it off

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

### takt mcp

Run Takt's MCP server on stdio.

Coding agents start it themselves: installing Takt registers it with them.

```text
Usage:
  takt mcp

Global options:
  -h, --help          Print this help
  -v, --verbose       Say more, the coordinator's own error details included
```

## Exit codes

```text
takt exits with:

  0    it did what was asked
  1    it failed
  2    the command line is wrong: an unknown command, option or argument
  3    there's no such job, machine or join code
  4    no coordinator answered, or this machine is in no fleet
  69   no machine that could run the job has the program its command begins
       with, so nothing was started
  75   only a person can end the job's wait (takt run and takt wait, when
       they print to no terminal). It stays queued, except in takt run
       with --rerun before-start or never: there it will not run. Also a
       job that waits for a seat that a job it runs in holds, when it
       can't have it: it never runs. And a before-start or never job
       that was taken out of the queue because the coordinator heard
       nothing from its takt run for too long
  76   the job was interrupted: its machine failed, slept or was needed, and
       its rerun policy keeps Takt from running it again; or takt run
       stopped waiting and can't tell whether it started or still will,
       as it does, like takt wait and takt logs -f, when the coordinator
       hasn't answered for 30 minutes. From takt cancel --if-queued: a
       machine has the job already, or it is over, so it was left alone
  130  you interrupted it (Ctrl-C)
  143  it was ended by SIGTERM

takt run, takt wait and takt logs -f exit with their job's own code.
When Takt itself can't run the job, they exit 1 and print a line that
starts with "takt:" on stderr. takt wait --json says which it was in its
"outcome": passed, failed, timeout, cancelled, infra or interrupted.
```

## Files

| | State | Cache (rebuildable) |
| :--- | :--- | :--- |
| Linux | `~/.local/state/takt` | `~/.cache/takt` |
| macOS | `~/Library/Application Support/takt` | `~/Library/Caches/takt` |
| Windows | `%LOCALAPPDATA%\takt\state` | `%LOCALAPPDATA%\takt\cache` |

The state holds `takt.db` (SQLite), job logs, the socket and the worker's key. The cache holds the image registry, build caches, job checkouts and VM images. `TAKT_STATE_DIR` and `TAKT_CACHE_DIR` move them. On Linux, set them in `~/.config/environment.d/takt.conf`.
