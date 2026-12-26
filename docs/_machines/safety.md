---
layout: default
title: Run Takt safely
nav_order: 4
seo:
  title: "Sandbox Claude Code and Codex jobs with MXC, Docker or VMs"
description: What a job can touch on each OS, how jobs are bounded, how machines join and talk, and what to trust.
---

# Run Takt safely

A protected agent session can still access your project. The isolation
settings below control the **jobs** that Claude Code, Codex or you send
to Takt. They do not change the agent's own permissions.

For a build that needs network access, start with a
[project container]({{ '/images/' | relative_url }}). For an offline test
with dependencies already present, check `takt doctor --mxc` and request
`--isolation sandbox`. For OS-specific tools that need a guest, configure
a VM and require [isolated execution](#execution-choices).

## What a job can touch

| Where | The job runs | It can touch |
| :--- | :--- | :--- |
| Linux, container job | in the project's container, as a non-root user | its checkout, its project's caches, the network, the secrets its project declares |
| Linux, native job (opt-in) | as the worker account in a separate checkout | whatever that account can access, including its services |
| MXC sandbox (experimental) | inside a worker-provided sandbox | the writable job folder, read-only Git objects, platform tools and declared job environment |
| Mac, native job (opt-in) | as the login user in a separate checkout | whatever that user can access |
| Mac, macOS VM job | in a fresh Tart VM, deleted after | its checkout, shared into the VM, and the network |
| Mac or Windows, container job | in the Linux VM's container (Tart on a Mac, WSL2 on Windows) | its checkout and caches inside the VM, and the network |
| Windows, job in a VM | in a fresh Windows 11 VM, deleted after | its checkout and the network |
| Windows, native job | as the account Takt runs as (`takt` on a system install), in a Job Object | whatever that account can |
| Linux or Mac, `--here` job | as you, in your checkout | whatever your user can |

Portable jobs with an image run in containers on the machine's own Docker, so Takt's account uses Docker the way any developer's account does. For code you don't trust, use machines you treat as disposable, or Takt's VMs.

Use `--here` and native jobs only for code you would run yourself. They have no sandbox. Automatic macOS jobs require MXC or a configured VM. See [Mac execution modes](/windows-and-macos/#macos).

## Execution choices

Use `takt run --isolation MODE`, the named job’s `isolation` key, or the MCP
`isolation` field. Select macOS or Windows with the usual features. Otherwise
the target for a native or sandbox job is Linux.

- `auto` uses the project's image for portable builds and respects OS settings.
  Portable Git jobs without images require a Linux MXC sandbox, unless the
  submitting machine has a [default devcontainer]({{ '/images/' | relative_url }}):
  then they run in its container, with network access. Automatic macOS and Windows
  jobs use offline MXC when eligible, otherwise a configured VM. Windows
  project setup requires a VM. Outside Git, local commands require `--here`.
- `isolated` requires the project container, or the submitting machine's default
  devcontainer when the project has none, or a VM for macOS or Windows.
  Missing infrastructure stops submission or leaves the job waiting for a suitable worker.
- `native` uses tools installed on the worker. It skips Windows guest setup.
  Only enable `TAKT_LINUX_NATIVE=1` in a non-root Linux worker's environment if
  you trust everyone who can submit jobs with that account's privileges.
- `sandbox` requires a successful probe of the bundled [MXC adapter](https://github.com/crmne/takt/tree/main/integrations/mxc).
  Check it locally with `takt doctor --mxc`. Set `TAKT_MXC=off` in the worker service to disable it.
  It requests a network-deny policy, so prepare dependencies in advance.
  A project declaring Windows guest setup needs a VM. Check `takt capabilities`
  before requesting a sandbox.

Explicit modes require a Git snapshot and cannot be combined with `--here`.
Takt does not install missing host tools or enable a VM to satisfy a request.

## Start every job through a program of your own

Set `TAKT_JOB_WRAPPER` in the worker's environment to put a program in front of every process Takt starts for a job, the project's prepare step included. It is a command line without a shell (`/opt/limits/run --class batch`, with quotes around a path that holds spaces) or a JSON array of strings.

- Takt runs `<wrapper> <the job's command line>`. The wrapper runs that command, in its own place (`exec "$@"`) or as its child, and ends with its exit code. That code is the job's.
- A stop goes to the job's whole process group, the wrapper included. On Windows it ends the job's Job Object, which holds the wrapper too.
- On Windows the command line the wrapper gets is `takt worker job-shell <base64>`, which runs the job's `cmd.exe` line exactly as written. The wrapper must be a program, not a batch file.
- When the wrapper is missing or can't be read, no job runs there, and the machine's card says why. Takt never falls back to running a job without it.
- Container and VM jobs don't start as the worker's own processes, so a machine with a wrapper offers neither and refuses one that still arrives.

Takt's own work for a job, such as checking its snapshot out with Git, doesn't go through the wrapper. Neither do containers a job starts itself.

## Nothing a job starts outlives it

When a native job ends, by itself, by a cancel, at its time limit or because its machine stopped taking jobs, Takt ends every process it left: in the background, under `nohup`, or in a session of its own. They get 2 seconds to finish by themselves, then TERM, and KILL 10 seconds later. The job's exit code stays its own, its log says how many processes were ended, and its memory, cores and seats stay taken until they are gone. This holds for `--here` jobs too, so a server that should stay up needs a job of its own that stays in the foreground.

- **Windows.** The job runs in a Job Object that no process can leave, and Windows ends what is in it with the job.
- **macOS and Linux.** Takt marks each job with a random `TAKT_JOB_MARK` in its environment and follows the processes it starts. It ends a process only when the mark, its parents or its process group prove that it is the job's, and its start time that it is still that process. Names and arguments decide nothing.
- **What it can't end.** Work a job hands to a service that was running already (launchd, systemd, a Docker daemon, a tmux server) isn't the job's process. On a Mac with System Integrity Protection, the environment of Apple's own programs is hidden, so one that a job starts in a new session through a parent that ends within a millisecond or so can be missed.

## The environment a job gets

A native job doesn't see the environment its worker was started in, which can hold a person's or a service's passwords. It gets the basics (`PATH`, `HOME`, the user's name, the temporary folder, the language, the XDG folders and, on Windows, the variables set for the whole machine), Takt's own `TAKT_CORES` and the like, and what the job brings with `--env` and secrets.

To give every job on a machine more, name the variables in `TAKT_JOB_ENV` in the worker's environment, separated by spaces or commas: `TAKT_JOB_ENV="JAVA_HOME ANDROID_* HTTPS_PROXY"`. Names that start with `TAKT_` are never passed on this way.

A native job still runs as the worker's account. It can read that account's files, and the environment of its other processes where the system allows it.

## The takt account

By default on Linux and Windows (and on a Mac with `--whole-machine`), Takt runs for the whole machine, as an unprivileged account of its own, `takt`: it runs the services and the jobs, and owns Takt's state, caches and programs. Jobs don't run as you, so a job can't read your home. The person who installed Takt is in the group `takt`, which lets them reach the coordinator's socket, deploy builds and restart Takt's services; `sudo takt system add-user <name>` adds someone else.

A `--here` job does run as you, in your checkout: on Linux and macOS the installer adds a sudo rule for exactly that. On a Windows system install a `--here` job is refused, since a service account can't act as you. Use the standalone binary with `takt setup --user` for a per-user service.

## How jobs are bounded

On every OS, jobs run inside limits the system enforces, so they can't take the memory your session needs:

| Where | Memory | CPU |
| :--- | :--- | :--- |
| Linux, container job | the jobs' shared budget, and Docker `--memory` as its own limit, with swap capped at the same value | `--cpu-shares` from its cores and priority, on every CPU |
| Linux, `--here` job | the jobs' shared budget, and a systemd scope in `takt-jobs.slice` with `MemoryMax` as its own limit, and `MemorySwapMax=0` so it can't swap beyond it | `CPUWeight` from its cores and priority, on every CPU |
| Linux, native job (opt-in) | as the worker account in a separate checkout | whatever that account can access, including its services |
| MXC sandbox (experimental) | inside a worker-provided sandbox | the writable job folder, read-only Git objects, platform tools and declared job environment |
| Mac, native job | Takt monitors the process tree and stops it at its memory limit | nice 10; the background state in Interactive mode |
| Mac, macOS VM job | the VM's size: the job's memory and cores (at least 4 GB and 2) | the VM's cores |
| Mac, container job | `--memory`, inside the Linux VM's fixed size | `--cpu-shares` |
| Windows, native job | the Job Object's memory limit | the lowest weight in Interactive mode |
| Windows job in a VM | the VM's size (at least 4 GB and 2 cores), and a Job Object inside | the VM's cores |
| Windows, container job | `--memory`, inside what WSL gives its VM | `--cpu-shares` |
| Mac, `--here` job | none: there is no systemd on a Mac, and the job says so | none |

On Linux (cgroup v2), all jobs share one memory budget: what is free, plus what they already use, less headroom for the system. The kernel holds them to it with `MemoryHigh` on their slices: past it, it takes memory back from the jobs and slows them, never your programs or agent sessions. A job's own limit is then three times its size, and only stops a runaway. When the machine still runs short, Takt sends its newest job back to the queue. See [admission control](/scheduling/#admission-control).

On Linux a job that reaches its own limit is stopped whole, not a process at a time: a `--here` job's scope has `OOMPolicy=kill` (its `memory.oom.group` on systemd older than 253), and the worker kills a container job's container at the first process the kernel kills in it. The job ends as a cap hit and runs again once with more memory.

On Linux, a job Takt stops (`takt cancel`, a timeout, a machine stopped) gets TERM first, so its traps and cleanup run, and KILL only for what is still there 10 seconds later: its scope's `TimeoutStopSec`, `docker stop --time 10` for its containers, and the same for a plain process group. Its log says so as it starts.

### Containers a `--here` job starts

A `--here` job that runs `docker run` or `docker compose` (a benchmark harness, a script that starts a database) does its work in containers the Docker daemon starts, outside the job's own scope. On Linux, Takt gives such a job a Docker socket of its own (`DOCKER_HOST`), which passes everything on to the machine's Docker and changes only how containers are created:

- They start in a slice of the job's own inside `takt-containers.slice` (once `takt machine setup-interactive` has made it), so systemd-oomd stops them before any agent session and `takt.slice`'s cap holds them.
- Each is capped at the job's memory, with no swap beyond it, however much it asks for, and `docker update` can't raise that.
- They carry the labels `takt.job` and `takt.attempt`, and the worker removes them, and the networks the job made, when the job ends, is cancelled, or is reaped after the worker restarts. The job's slice goes when it ends too, a job run without a coordinator included; the polkit rule `takt machine setup-interactive` writes lets Takt's user stop these slices and nothing else, so run that command once on each machine.
- What they use counts toward the job's use, and the job and its containers together are held to its cap: over it, both are stopped as a cap hit. A container killed at its cap stops the job too.

Not contained: a client given another host or context (`DOCKER_HOST` or `DOCKER_CONTEXT` in the job's `--env`, a person's own Docker context, `docker -H`), a program that opens `/var/run/docker.sock` itself, Podman, nerdctl and Buildah, and the build steps of `docker build`, which the daemon runs in its own processes. Without `takt-containers.slice` (Docker's `cgroupfs` driver, rootless Docker, or the setup not run) the containers stay in Docker's own cgroup: still capped, labelled and removed, but not counted toward the job. On a Mac, a `--here` job's containers run in Docker's own VM. Access to Docker is access to the machine: this keeps honest work within its limits, and is no sandbox.

### Agent sessions

`takt agent -- COMMAND` limits the memory an agent and its children can use together, even on a single machine. With no override, Takt uses a quarter of physical memory or 2 GiB above the session's soft threshold, whichever is larger. The threshold is a fifth of physical memory with a 4 GiB minimum. To pick a different cap, use `takt agent --mem-max 8G -- COMMAND`. On macOS and Windows, give a positive whole number of bytes, or use a binary suffix such as `512M` or `8G`. Only Linux supports `--mem-high`.

On Linux, `takt agent` and `takt protect --self` put sessions in `takt-agents.slice` with a `MemoryLow` guarantee, jobs run in slices that systemd-oomd stops first, and the parent `takt.slice` is capped at about 90% of memory. A session that reaches its own `MemoryHigh` is throttled, not killed: everything in it slows down while the machine may have memory to spare. Takt's hook then tells the agent which processes in its session use the most memory (see [the hook](/hook/#when-a-session-is-at-its-memory-cap)). Its worker reports such a session apart from the machine: the dashboard shows it as a row of its own under the machine ("Claude session · webapp, at its 12G cap · 98% stalled", its biggest processes once clicked), the machine's pressure leaves it out, and the machine keeps taking jobs.

On macOS, a separate watcher samples the physical memory footprint of the process tree once per second. It stops the largest child if the session exceeds its cap. If the agent alone exceeds it, the watcher stops the agent. Memory can briefly exceed the cap between samples. A process that detaches and leaves the tree is outside this accounting.

On Windows, a Job Object caps committed memory. Allocations beyond the limit fail. A program that cannot handle that failure may exit. The launcher joins the job before starting the agent so child processes inherit the cap. Attaching later with `takt protect --self` covers the agent and future children. Existing children may remain outside.

On macOS and Windows, `takt protect --self` looks for an already protected session or a recognized agent among its ancestors. When it cannot identify one, start the agent through `takt agent` instead. Neither system reserves a Linux-style memory floor for agents.

[Interactive mode](/sleep-and-wake/#interactive-mode) keeps cores and memory free for whoever is at the keyboard.

## How machines join and talk

- **Approval.** A machine running the installer shows a short code; it joins only once someone approves that code on the coordinator's dashboard or with `takt approve <code>` on a machine in the fleet. Approve a machine only when the coordinator shows the code the machine shows: the code is made from the coordinator's key and a random number from each side, so neither side can choose it, and a machine in between that answers the installer in the coordinator's place shows another code. `takt join <host>` and a line from `takt join-command` carry a one-time token instead, which expires after a day unused. The worker that first connects with it is given a credential of its own over the pinned connection, keeps that in its config, and the token stops working: a join line read later from a shell's history or a process list joins nothing. On Linux and macOS the installer hands the token to Takt in a file only you can read, and `takt join <host>` sends it over SSH's input, so it isn't among a process's arguments; the join line you paste yourself, and the Windows installer, do carry it there until the machine has joined.
- **Tunnels.** For `takt join --tunnel`, the coordinator puts a key of its own on the host, allowed only to listen on the host's `127.0.0.1:7743`: no shell, no pty. `takt remove` takes it back out when the machine's worker next connects, for a worker that runs as you and for one installed for the whole machine. On a Mac installed for the whole machine, a key added for root stays until `sudo takt uninstall` there.
- **A pinned key.** The installer and every worker connection trust the coordinator's TLS key, pinned at join time, not its name or address. A join line or join code carries that key, so a machine on your network can't pretend to be your coordinator. An installer that finds the fleet on the network has no key to start from: it takes the key of whatever answers, and the approval code is what tells you it reached your coordinator. If the codes differ, don't approve.
- **Outbound only.** Workers dial out to the coordinator and open no ports. Takt uses no SSH.
- **Names.** A machine can't join under the name of a machine that is in the fleet: an approved request joins as the name you approved, `takt join <host>` as the name it chose, and a pasted join line is refused when its name is taken. To put a machine back after it was wiped or replaced, print its line with `takt join-command --replace <machine>`, or `takt remove <machine>` first. A machine that joins its own coordinator again shows the credential it has, and keeps its name.
- **Revocation.** `takt remove <machine>` revokes its token at once, and the worker uninstalls itself when it next connects.
- **The CLI and MCP** reach the coordinator through a local socket on its machine, and with the worker's token from other joined machines. A joined machine's token can send jobs to every other machine, and what a job runs as on a machine is in the table above: a machine in your fleet is a machine you trust with the others. For one you trust less, turn **Trusted** off for it (`takt machine set <machine> --trusted off`, from another machine): new jobs then run only on that machine with their normal isolation. The coordinator still receives the project snapshot. Commands on the machine can't cancel others' jobs, sleep and wake other machines, change their settings, add or remove machines, or make itself trusted again.
- **Native jobs and the token.** A native job runs as the worker's account, so it can read the worker's token and do with it what a person at that machine can: submit jobs to every machine that takes them, cancel jobs, change settings, add and remove machines. On the coordinator's own machine it can use the local socket the same way. Turn **Trusted** off for machines that only run jobs: a stolen token then reaches no other machine. It can still take that machine's place in the fleet, and so get the jobs sent to it, until `takt remove`.
- **Job VMs.** The worker in a Windows job's VM gets a token for that one job. With it the worker links up and reports to the event log, and nothing else: the code the job runs can read the token, and it can't submit or cancel jobs, read the fleet, or reach the image registry with it.

## Secrets

Secrets are sealed to the one worker that runs the job; the coordinator only relays ciphertext and deletes it when the job ends. See [Keep secrets](/secrets/).

## Updates

Workers move to the coordinator's version, and only to it. Where a package manager installed Takt (apt, dnf, pacman, Homebrew), the worker asks that package manager for exactly that version, from the signed repository it already trusts, and never writes over a file the package owns. A whole-machine Linux install's worker runs as Takt's account, so it leaves the version it wants in its state folder and restarts; its service's `takt system repair`, which runs as root before each start, reads it as a version and nothing else, and asks the package manager for that version of `takt` alone. Where nothing owns the program, the worker replaces itself: with a release's build, downloaded from the release and checked against its `checksums.txt` and that file's Ed25519 signature, made with Takt's release key, whose public half each build carries; with a development build, fetched from the coordinator over the pinned connection. A machine on a release never moves to a pre-release on its own.

On Linux, a whole-machine install's worker service runs `takt system repair` as root before each start, so a worker that updated puts back the sudo rule, polkit rules and slices its new build expects; it changes only a file that differs from what that build writes. Deploying a build from source with `script/deploy-local` first runs canary jobs with it on every kind of machine in the fleet, and makes it live only when they pass.
