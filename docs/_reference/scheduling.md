---
layout: default
title: How scheduling works
nav_order: 4
redirect_from:
  - /design/
  - /prior-art/
description: "How Takt's job scheduler works, in the vocabulary of Borg, Kubernetes and Nomad: admission by measured memory and CPU, spread scoring, learned sizing, wake-on-demand and rescheduling."
---

# How scheduling works

Takt has one coordinator with a central queue, and a worker on each machine. The scheduler is a pure function: given a snapshot of machines, running jobs, the queue and run history, it returns a list of actions (start, wait, cancel). The coordinator runs it whenever something changes. State lives in one SQLite database.

Takt decides the three things the kernel can't: which machine a job runs on, when it starts, and which job yields when memory runs short. Everything else it leaves to the kernel. Every number is a measurement or a forecast from one, and the only hard wall is the machine.

This page uses the usual cluster-scheduling words. If you only want to build with agents, the short version is: **say what a job needs, leave the size out, and Takt puts it where it fits without hurting anything else.**

## A job's life

1. **Submit.** `takt run` snapshots the working tree as a git commit, uncommitted changes included, and pushes it to the coordinator. The coordinator keeps one store per repository, which its linked worktrees (`git worktree add`) share, so a new worktree's first job sends only the commits the coordinator doesn't have yet, not the repository's whole history.
2. **Size.** The scheduler forecasts the job's size from its history, and from what it asked ([learned sizing](#learned-sizing)).
3. **Place.** The job is filtered, scored and bound to a machine, or stays queued with a reason.
4. **Run.** The worker fetches the commit (only what its copy of the repository lacks), starts the job in the selected container, VM or native checkout, and streams the log.
5. **Report.** The worker reports the exit code, peak memory, CPU and GPU memory, which feed back into sizing. Files the job declared as artifacts come back to your checkout, whether it passed or failed, and so do the screenshots a failed job's log names (`tmp/screenshots/`, `tmp/capybara/`).

Binding is late: a job stays in the central queue until a machine has room, and is never pre-assigned to a per-machine queue (as in Sparrow).

## Queue order and priority classes

Four priority classes: `P0` (landing a change), `P1` (checks, the default), `P2` (exploration), `P3` (idle). The queue is ordered by priority, then age. To keep a steady stream of checks from holding exploration back forever, a `P2` or `P3` job that has waited 30 minutes queues one class higher (`P3` as `P2`, `P2` as `P1`); `P1` never ages into `P0`, which stays for landing. A job that can't be placed doesn't block the jobs behind it: each scheduling pass considers every queued job, so a small job runs as soon as it fits somewhere (no head-of-line blocking).

Takt never stops a running job to make room for a more urgent one. A higher priority starts first when room frees up, and gets a larger CPU weight while it runs. Only a machine short of memory sends a job back to the queue ([below](#when-memory-runs-short)).

Takt never keeps a machine idle for a job that can't start yet. A large job waits until enough frees up on a machine it fits, and smaller jobs behind it run meanwhile wherever they fit. When room frees up, the queue order decides who gets it, so the large job goes first if it is ahead. A large job that has to start soon should be submitted in a higher class. A job that an asleep machine could take waits for that machine's wake instead, and a request no machine could ever satisfy is clamped (below).

GPU memory is the one thing a waiting job holds (and memory, under the [held memory policy](#memory-by-promise)). Once a job has waited a minute for it, jobs behind it take none on the machines it waits for, so a stream of small GPU jobs can't keep a bigger one waiting for good. That holds for every job expected to take GPU memory there, whether or not it passed `--gpu-mem`.

## Feasibility filtering

A machine is **feasible** for a job only if all of these hold:

- **Constraints.** It is online, not asleep (or its lid closed), not stopped by its owner, not in a failure cooldown, and has every feature the job needs (`darwin`, `windows`, `cuda`, `arm64`...). A job in its project's container gets `browser` from its image, not from the machine, so any machine that runs containers, a Mac's Linux VM included, takes it. Before such a job runs, the worker checks its image has a Chromium (on its `PATH` or in Playwright's cache), once per image; if it has none, the job fails at once, since every machine builds the same image, and says to add it to the project's `.devcontainer/` (which Takt uses before a root `Dockerfile`), not to a production image. Jobs name needs, never machines.
- **Programs.** It has every program the job names with `--feature tool:NAME`, such as `tool:ffmpeg`, and the one its command begins with, as far as Takt knows ([below](#programs)).
- **Labels.** It accepts every [label](#labels) of the job.
- **Size.** The job's size fits the machine at all: its memory, less what Interactive mode keeps, and its GPU memory.
- **Room now.** The machine has memory, CPU and GPU memory for it at this moment ([admission control](#admission-control)).
- **Limits per kind.** At most two macOS VMs per Mac and two Windows VMs per host.
- **Disk.** At least 10% of the disk its jobs write to is free (5% of its own disk for a Mac's Linux VM).

A request no machine can ever satisfy is clamped to the most the biggest feasible machine could give, and the job says so when it asked for that size (`--mem`); a size Takt chose itself, such as a Windows job's 4 GB, is clamped without a word. A job whose needs no machine has, and no setting could give, is rejected at submit with the reason.

### Labels

A label says what a job is, for a fleet where not every machine may see everything: a home server in a work fleet, a work laptop in a home one. `takt run --label work` (repeatable), `labels` in `takt.yml`, or `labels` over MCP.

`takt machine set home-server --accept-labels personal` makes that machine take only jobs whose every label is in its list. A job without a label is refused there too, since nobody said what it is. A machine without a list takes every job, as before, and an empty value clears the list. Jobs running there when the list changes finish.

A machine gets nothing of a job it doesn't accept: no commits, no command, no log. The coordinator checks before it asks the machine anything, and again right before it sends the job. The worker keeps the list too, on disk, and refuses such a call before reading any of it. A machine with a list whose Takt is too old to check it gets no job at all until it is updated. `takt status`, `takt logs` and `takt wait` on that machine don't show those jobs either, unless they were submitted there. The coordinator's own machine holds every job's files and log, whatever its list says. A list belongs on the other machines.

A `takt run` inside a job, whatever it asks for, gets the labels of the job it runs in on top of its own. Takt finds that job by the processes above it as well as by `TAKT_JOB_ID`, so a script that clears its environment changes nothing. On a Mac, a process that left its job's process tree and cleared its environment too isn't recognised.

A job no machine accepts is refused at submit. A list is changed only from a trusted machine. When a machine joins a coordinator that doesn't know its list, its worker's list stands.

### Programs

A command whose program isn't on a machine would end there with the shell's exit code 127. So before a job that runs on the machine itself starts, its worker looks up the program its first command begins with (the `prepare` command, if the project has one), on the job's own search path and in its folder. If it is missing, nothing starts: the job goes back to the queue, saying which program which machine lacks, and keeps off that machine for 15 minutes or until the program is there. Other jobs that begin with the same program keep off it too, until a probe finds it.

Quotes and escaped spaces are read as `sh` reads them, and on Windows as `cmd.exe` does, so `"/opt/my tools/prog" x` is looked up too. A command whose program Takt can't read with certainty just starts: one that begins with an assignment, a variable or a substitution, with a word of the shell's own, or with `^` or `%` on Windows, and one that goes on when the program fails (`prog || other`).

When no machine that could run the job is left, it fails without having started, with exit code 69, so a caller can tell that from a 127 of its own and run the command another way.

Takt looks only when it is certain what the shell would look up. A builtin, a variable, a substitution, a pattern, or a command that may go on without its first program (`foo || bar`, `foo; bar`) starts as it is. So does a job in a container, a VM, a sandbox or a job wrapper (`TAKT_JOB_WRAPPER`), which may bring programs of their own, and a `--here` job.

`--feature tool:NAME` asks beforehand, for a program that a script calls. The worker looks for any name with the search path its jobs get, and answers yes or no, never where. A job no machine has the program for is refused at submit.

## Admission control

A job starts on a machine when the machine has room for it now. Where Takt can measure what jobs use, room is measured. Elsewhere it adds up the sizes jobs reserved.

| Where the job runs | Memory | CPU |
| :--- | :--- | :--- |
| Linux (cgroup v2) | measured: what the jobs there really use | measured: CPU use and CPU pressure |
| A Mac's Linux VM (container jobs) | measured: what Docker says each job's container uses, against the VM's memory | reserved cores, up to 2x while the Mac's CPU is under 85% busy |
| macOS and Windows VMs | reserved: a VM holds its whole size | reserved cores, as above |
| Native macOS and Windows | measured when every running job is native and has a reading | the host's measured load with room for new jobs |
| Windows Linux VM (WSL 2) | reserved sizes | reserved cores, as above |

GPU memory is measured on NVIDIA cards under Linux ([below](#gpu-memory)). On other cards it is reserved, from `--gpu-mem`.

### Memory by measurement

On Linux, all jobs share one **budget**: the memory free now, plus what the jobs already use, less headroom for the system (5% of RAM, between 512 MB and 2 GB; in Interactive mode what it keeps for the person, 4 GB unless set for the machine). The budget moves with what you and your sessions use. The kernel holds the jobs to it (`MemoryHigh` on their slices): past it, it takes memory back from the jobs and slows them, never your programs or agent sessions.

Against that budget, each running job counts for what it takes:

- A job that has run 5 minutes counts at what it uses, plus 10%.
- A younger job hasn't grown to its size yet, so it counts at what an ordinary run of it uses, or at its use plus 10% when that is more. An ordinary run is the median peak of its past runs; with none, what its project's similar jobs used; else its whole size.
- A job in a VM counts at the VM's size.

A new job starts when an ordinary run of it fits in what is left, with spare room for one bad run: the largest gap, among it and the young jobs there, between a job's forecast size and its ordinary run. Takt keeps room for one such surprise at a time, since jobs rarely have their worst run together. The machine's memory pressure outside its jobs (PSI `some avg10`) must also be under 10%. A job that waits for memory says so: *2 GB of 31 GB of the memory for jobs free, needs 3 GB plus 1 GB spare for a bigger run*.

So memory a job asked for but doesn't use no longer keeps others waiting.

A job's own memory limit there is three times its size. It only stops a runaway: the budget is what keeps the machine safe. A job that reaches its own limit is stopped whole and [runs again once with more](#rescheduling).

Container jobs in a Mac's Linux VM start the same way, against the VM's memory less a tenth (at least 512 MB) for the VM's own system. Each keeps a limit of its size.

On macOS, Takt samples native jobs' process trees. On Windows, it reads CPU accounting and the private resident memory of the processes in each native job's Job Object. When every running job is native and has a memory reading, Takt uses the same past-run estimates and spare room for growth. Native jobs keep their individual limits. They share no system-wide Takt ceiling. If any reading is missing, or a VM job is running on the host, admission uses reservations.

### Memory by reservation

A macOS or Windows VM holds its whole size, whatever the job in it uses. Containers in WSL 2 also use reservations. A job starts when the sizes reserved on the machine, plus its own, fit the machine's memory (less what Interactive mode keeps), and the memory free right now covers the job plus the headroom above. Each job runs under a hard limit of its size (see [how jobs are bounded](/safety/#how-jobs-are-bounded)).

Learned sizes keep those reservations close to what jobs use.

### Memory by promise

Both ways above lend out memory a job doesn't use yet. That suits a fleet whose jobs have run before. A job nobody has seen run can sit at 2 GB for ten minutes and then take 30. When several of those share a machine, they grow into room that was given away. `takt fleet set --memory-policy held` is for that:

- **Each job is promised its memory when it starts, and keeps the promise until it exits.** It counts at the larger of its promise and what it uses now. A quiet period never lowers a promise, and use above it raises it for good. The coordinator stores promises, so a restart keeps them.
- **A new job starts only where its own promise fits** in what is free now, less what is kept for the person, less what every running job may still take of its promise. The promises on a machine never add up to more than its memory less what is kept.
- **What is kept for the person covers what their programs use already.** With 16 GB kept and 10 GB in use by programs outside Takt's jobs, 6 GB more stay free. When their programs use all of it or more, a safety margin still stays free: 4 GB, or a quarter of a small machine's memory (`takt fleet set --safety-mem`).
- **What counts as free is what the system gives at once.** A Mac says memory that programs hold is available, since it could compress it, so there only free, purgeable and file-backed memory counts. On Windows, what it can still commit is a second ceiling, less the safety margin only.
- **A machine whose system says memory is short takes nothing:** macOS memory pressure at warning or critical, or Windows' own low-memory signal.
- **The promise is the largest measured peak plus 25%**, from the job's own runs, else from its project's runs of the same family. One run is enough. A job that asks with `--mem` gets at least what it asked.
- **With no run to go by, the command's text gives a guess.** Linters, small image tools and test runners on one to three files are light: 4 GB. Everything else is 32 GB: known heavy programs (game engines, `xcodebuild`, Gradle, compilers, image builds, `pg_restore`), and commands Takt doesn't know. `takt fleet set` changes the three sizes and adds programs to either list.
- **A guess never waits for a large machine.** A native macOS or Windows job sized by a guess starts at once on the machine with the most room, with what that machine has where it is less than the guess, down to 2 GB. Its promise grows with its use. What a job asked for with `--mem`, and what its runs used, is never cut down.
- **A job is stopped far above its promise.** A native macOS or Windows job may grow to twice its promise or its guess, or 24 GB if that is more, while its machine has room. Once it is past its promise and the machine has no room left, or its system has said for 10 seconds that memory is short, Takt stops it. Only one job is stopped at a time: the one furthest past its promise, and of equals the one that started last. The next one follows only if the machine is still short once that one is gone, or after 5 seconds if it hangs. A stopped job runs again once with more, unless its [rerun policy](#jobs-that-must-not-run-twice) says otherwise. On Linux, in containers and in VMs, jobs keep the limits they have under the other policy.
- **An older job isn't starved.** Once a job has waited a minute for memory, one machine is kept for it: jobs behind it start there only if it would still fit beside them.
- **On Linux, in containers and in VMs a job can't grow**, so there a guess waits up to two minutes for a machine that has all of it. Then it is promised all the largest one has.

Small jobs go where they leave the most room for unknown ones, so they fill the corners first. History is kept under a finer name than by default: `python3 a.py` apart from `python3 b.py`, and a test runner on a few files apart from the whole suite.

### CPU

On Linux no cores are fenced or pinned. A job runs on every core, and the kernel shares them by the jobs' weights, which come from their cores and priority. Exceeding its cores slows neighbours a little and kills nothing.

A job starts by what the machine measures. Up to 85% CPU use a machine simply takes the job. Past that it takes one more job at a time, each once the last has shown its load (15 seconds), while its CPU pressure (the share of the time work waits for a CPU) stays under 30%. The wait reason then reads "CPU 97% busy, and its work waits for a CPU 34% of the time". In Interactive mode the cores kept for the person come off that 85%, and the machine stops there.

A macOS or Windows machine running measured native jobs checks host CPU load plus what the arriving job expects to use. It stops admitting new jobs at its normal CPU threshold, with room for a large job to start by itself. With reservations, it admits up to 2x its cores while measured CPU use stays under 85%. If no eligible machine has the requested cores, the job may get an **elastic grant** of at least half.

Neither macOS nor Windows says how long work waits for a CPU: a Mac with hundreds of runnable processes can report a third of its CPU idle while background work waits for minutes. So the worker there times the smallest process there is, every 10 seconds, at the priority jobs get. While one is still waiting after 5 seconds, jobs would starve, and no new job starts there. There is never more than one, and a stuck one is left waiting. `takt fleet`, `takt status -v`, `takt doctor` and the wait reasons say so: "starved: a tiny process at its jobs' priority has waited 1m29s for processor time".

A tiny process often gets through at once where a job would crawl. So after it the worker runs one that keeps busy, for a second at most and a tenth of a second on an idle machine, and sees how much of a processor it gets. In Interactive mode this matters most: a Mac with Apple silicon then runs jobs on its efficiency cores only, which other work can fill while the machine's CPU use looks low. When the middle one of the last three gets less than 40% of a processor, the machine is **overloaded by other work**, until it is back at 60%. So is one whose last tiny process took 5 seconds, until three take less than 2, and one that hasn't answered for 40 seconds. While Takt's own jobs use half of the cores jobs can get there, the measurement counts as fine: they don't make their machine look overloaded.

- A job goes to any other machine that has room first, also to one it has to wake.
- With none, it waits up to 3 minutes. The reason reads "overloaded by other work (a job would get about 18% of a processor); a job that has waited 3 minutes starts there anyway".
- Then the least overloaded machine takes it. Such a machine takes one job every 3 minutes, or the next as soon as none runs there.
- A job sent to one machine with `--machine` or `--here` goes by the same rule.

Linux machines go by their CPU pressure instead, as above.

**`--cores` is a hint, not a fence.** A test runner or build tool starts a worker per core it sees, so every job gets variables that say how many to start, unless it sets them itself: `TAKT_CORES`, `PARALLEL_WORKERS` (Rails), `OMP_NUM_THREADS`, `CARGO_BUILD_JOBS`, `GOMAXPROCS`, `MAKEFLAGS`, `CMAKE_BUILD_PARALLEL_LEVEL` and `PYTEST_XDIST_AUTO_NUM_WORKERS`. The number is the job's cores, and at least a quarter of the machine's (two at least).

### GPU memory

The [dashboard’s VRAM bars]({{ '/dashboard/#why-is-a-job-waiting-for-gpu-memory-when-the-gpu-is-idle' | relative_url }}) show each card’s usage and, where measured, how much room is left for new jobs.

A GPU's memory can't be taken back from a job. A job that asks a full card for more fails, or goes on and writes garbage. So on NVIDIA cards under Linux, Takt starts GPU jobs by what the card really has free. Its worker reads what each process holds on the card (`nvidia-smi`), and tells jobs apart by their cgroups.

Every job that passes `--gpu-mem` or asks for a GPU capability the card offers (`cuda`, `nvenc`, `vulkan`, `opengl`) has a **forecast**, the GPU memory it is expected to take:

- what it asked with `--gpu-mem`;
- else the median peak of its own passing runs;
- else what its project's similar jobs used (the same command and features);
- else 4 GB, for a first run.

The job starts when its forecast fits in the card's memory, less:

- what is in use on the card now, by anything: Takt's jobs, a desktop, a model server someone started by hand;
- what the jobs that started in the last 10 minutes are still expected to take (each one's forecast less what it holds so far), since a job may pull its image and load its model before it takes its memory;
- headroom of a twentieth of the card, between 256 MB and 1 GB.

A forecast is never more than the card less that headroom, so a job alone on a card starts. A job that waits says so: *4 GB of 24 GB GPU memory free, after 3 GB kept for jobs still loading, needs about 6 GB, as its past runs*. On a machine with several such cards, the one with the most room counts.

Each run records the most GPU memory its processes held, and its result says it: *used 3.1G of 4G reserved, 2.6G GPU memory*. Takt only decides when the job starts. It sets no limit on a job's GPU memory, so pass `--gpu-mem` for a job whose first run needs more than 4 GB.

On other cards (AMD, Intel, a Windows machine's) Takt can't see what each job holds. There GPU memory is reserved: jobs that pass `--gpu-mem` start while their sum fits the cards' memory, and a job without it counts for none.

### When memory runs short

Jobs that grow after they start can still leave a Linux machine short of memory. When its `MemAvailable` falls below the headroom above, when memory pressure outside its jobs reaches 25%, or when its jobs fill their budget and stall there, Takt sends one job running there back to the queue: the lowest priority class first, and in it the newest, which loses the least work. The job keeps its id, reruns later or on another machine, and no failure is counted; its log says *build-box was short of memory (...), so Takt sent this job back to the queue to free it*. Takt waits 30 seconds before it sends another from the same machine, so each one's memory comes back first.

Agent sessions are protected apart from jobs. On Linux they get a guaranteed floor (`MemoryLow` on `takt-agents.slice`), and systemd-oomd stops jobs first. When a session reaches its own memory cap and the kernel kills one of its processes, such as a build or a `takt wait` it started, the session keeps running (`OOMPolicy=continue` on its scope, from systemd 253). On macOS a watcher samples each agent's process tree. On Windows a Job Object enforces the memory limit. See [agent session limits](/safety/#agent-sessions).

### Seats

Some things the fleet has only so many of, whatever the machine: a licence that two machines may not use at once, a test account, a phone on a desk. `takt fleet set --seats unity=1,test-phone=2` says how many there are, and `takt run --seat unity=1` (`seats` in `takt.yml` and over MCP) that a job takes one. The job waits in the queue until enough are free.

A seat is free again only once nothing of the job is left: no process, no container. Takt asks the job's machine after every end, a cancel, a lost link and a restart included. The worker stops what the job left behind and answers when it is gone, or when the machine has restarted since. A machine that doesn't answer proves nothing, so its seat stays taken until it is back. `takt fleet` lists who holds seats and what a job that is over still waits for. For a machine that is gone for good, `takt fleet free-seat JOB` gives the seat back on your word.

A job that holds a seat can start another one that needs it too, and wait for it. The inner job then runs under the outer one's seat, on the same machine, and ahead of the queue: the two count as one, and the seat is free once nothing of either is left. Several inner jobs take turns. An inner job that can't run on that machine, or needs more seats than the outer one holds, takes free seats as any other job does. When it could only wait for good, because every job that could give a seat back waits for it, `takt run` ends at once with exit 75 and names the outer job. If it only lacks room beside the outer job, and nothing else that runs there could make some, `takt run` stops waiting after 30 seconds, as when only a person can end the wait. A job started with `--detach` is never refused: the outer job may end without it.

When programs outside Takt need the same thing and take turns by making a folder, give the machine that folder: `takt machine set build-box --seat-lock 'unity=~/unity.lock'`. `~` is the home folder of the account the worker runs as. A worker that was started with another home folder (`HOME`) needs the whole path, and `takt fleet` says so. A job that holds the seat then starts there only once its worker has made the folder, and writes into its file `holder` that a Takt job has it, which one, from which machine, the first word of its command and since when. While somebody else has it, the job goes to another machine with a free seat, or waits, and `takt status` and `takt fleet` show what their `holder` file says. The worker removes the folder with the proof that frees the seat, after a crash too, and only while `holder` still names that job. It never removes anybody else's, however old. If a job's lock can't be told from somebody else's, or nothing proves that the job is gone, it stays, and `takt fleet` says why. `takt fleet free-seat` leaves the folder alone.

A program inside a job must not wait for the folder its own job holds. The job's environment has the full paths of those folders in `TAKT_SEAT_LOCKS`, separated by `:` (`;` on Windows):

```sh
lock=/home/build/unity.lock   # the whole path: a job has its worker's HOME
case ":$TAKT_SEAT_LOCKS:" in
  *":$lock:"*) ;;                                  # this job has it
  *) until mkdir "$lock"; do sleep 5; done ;;
esac
```

A job with a seat never runs without the coordinator, and doesn't run in a Windows VM yet. On a Mac, where a job has no cgroup, the worker finds a job's processes by their parents, their process group and a variable in their environment (`TAKT_ATTEMPT`). A process that sheds all three within a second isn't found.

## Placement and scoring

Among feasible machines, Takt picks one by these keys, in order:

1. **No overcommit.** A machine whose jobs' cores, with this job's, stay within its own beats one that would go past them.
2. **No avoidable VM.** A Linux machine's own Docker beats a Mac's Linux VM or WSL 2, and a joined Windows machine beats a Windows VM: no boot, and no share of a host held for the VM.
3. **Spread score.** The share of cores and memory left free after placing the job: measured CPU use where it is higher than the jobs' cores, and the measured budget for jobs where there is one. Highest wins. This is spread (worst fit), not bin packing: on a few machines people also use, keeping load even matters more than leaving whole machines empty.
4. **Not the coordinator's machine**, where someone is most likely working.
5. **Image locality.** A machine that already holds the project's newest image (no pull, no build).

Building a project's image on a machine that hasn't it takes minutes (a Mac's Linux VM or WSL 2 spends them on apt and bundle), longer than many test suites run. So for a job whose history says it runs for less than 3 minutes, image locality comes right after overcommit, before everything else, and a machine with the image that would overcommit still beats one without it. When only machines without its image have room, such a job waits up to 3 minutes for one that has it (*waits up to 3 minutes for build-box, which has its image ready: building it on mac-mini would take longer than the job runs*), then builds where there is room. A job with no history, or a longer one, is placed by room as above.

## Wake-on-demand

Sleeping machines are capacity too. When a job has no feasible awake machine, or the best one would have to overcommit, and an asleep machine with auto-sleep on would take it outright, the coordinator wakes that machine with Wake-on-LAN and holds the job for it. Jobs held for the same machine count against it, so one wake isn't promised to more work than fits. If the machine isn't back within 3 minutes, the job overcommits after all.

An auto-sleep machine sleeps after 10 minutes with no jobs (or the time set for it with `takt machine set MACHINE --auto-sleep-after`), when nothing queued could run on it. See [Sleep and wake machines](/sleep-and-wake/).

## Learned sizing

Agents are bad at guessing resource requests. They over-ask by habit, which strands capacity, or under-ask, which gets jobs killed. Takt forecasts instead. Each job has a kind (its name, within its project), and every run records its peak memory and average cores.

The learned size is:

- **memory:** the larger of the p95 and the maximum peak, plus 25%, rounded up to 512 MB (at least 1 GB);
- **cores:** the p95 of average cores used, plus 25%, rounded up.

The effective request then follows these rules:

| The job asks | Its size | Its own limit |
| :--- | :--- | :--- |
| nothing | the learned size; with no history, its project's similar jobs, else 2 GB and 1 core | its size |
| far more than learned: over 2x after one run, or any amount over after three | the learned size | what it asked |
| less than its measured peak | the peak | its size |
| about what it uses | what it asked | what it asked |

The size is what a machine that reserves books for the job, and on a machine that measures, the most Takt expects it to grow to. The limit is tripled where jobs share a budget ([above](#memory-by-measurement)). So an over-ask no longer strands free memory, and the job still keeps its own limit as a safety margin. When a job asks at least twice its peak over at least three runs, Takt tells the agent: *this job peaked at 2.8G over the last 5 runs; ask --mem 4G (or omit --mem: Takt reserves 4 GB)*. A memory-cap kill is recorded too, at its cap, which says only that the job needs more: when no run reached more, the next estimate is 1.5x that cap, the step its retry got, and the hint says *a run of this job was stopped at its 3 GB memory cap, so it needs more than that; ask --mem 5G (or omit --mem: Takt reserves 4.5 GB)*, never the cap as its peak. One cap kill may be an accident (a leak in one branch) rather than what the job needs, so it sizes only until the runs after it say otherwise: once three passing runs recorded after it each used less than that cap, the kill stops counting, and the job is sized from its passing runs again. A job that really needs more passes above the cap, or is killed again, and stays sized up. Only passing runs and memory-cap kills set the learned size. A failed run may have stopped before its real work (a missing database), so its peak can only raise the size above what passing runs used, and alone it never sizes a job below the 2 GB default; a run that failed within 10 seconds, or for an infrastructure reason, counts for nothing.

A job whose name has no history yet (names that change every run, such as "app: test <files>") is sized from its project's other jobs of the same family: the same command (as `bin/rails test` or `go test`) and the same features (`browser`). It takes the 90th percentile of what those jobs needed, plus the same margin, and never less than the 2 GB default; it needs at least two such runs. The result line says where an unsized job's size came from: *used 4.1G of 6G reserved (sized from 12 runs of similar bin/rails test +browser jobs)*. A job with no such runs yet gets the 2 GB default, and its result says only what it used: *used 3M of 2G reserved*. A `--here` job on Linux whose containers ran in its own slice (see [how jobs are bounded](/safety/#how-jobs-are-bounded)) is measured with them: its result reads *used 6G of 14G asked (with the containers it started)*, and its run sizes the next. A run whose work went elsewhere (a `docker build`, which the daemon runs itself, or containers on another Docker host) measured only the client, so it sizes nothing and its result says *(not counting the containers it started)*.

Cores work the same way, with one more rule: since CPU is a weight, a job that uses more cores than it asks counts at what it really uses.

## Rescheduling

- **Memory limit.** A job killed at its own limit is requeued once with 1.5x the memory it reached (bounded by the biggest machine), and placed again. On Linux the first process the kernel kills at the cap stops the whole job: a `--here` job's scope goes at once (`OOMPolicy=kill`, which sets `memory.oom.group`), and a container job's container within a fraction of a second, so the kernel never kills its processes one at a time while the job starts new ones. Its log says it in one line, *stopped at its 4G memory cap; retrying with 6G*, and so does the result of a job stopped there again (*stopped at its 6G memory cap; it was retried once already, so ask for more with --mem*). A cap hit is never reported as an infrastructure failure, even when the job's runner was lost with it. A kill that nothing ties to the cap (a `kill -9` from outside, a command that exits 137 by itself) is no cap hit: the job fails with exit 137, its files come back, and its next run gets no more memory.
- **Infrastructure failure.** A run that ended without a result (its runner was lost) or a known crash pattern requeues the job once on another machine. It is never blamed on the commit. A `--here` job is the exception: it runs in your folder as it is, and what it already did there isn't undone, so it is never run again by itself. It ends as lost and says why, for example *the job's runner on build-box ended without a result (its worker restarted, or the runner was stopped); it was not rerun because --here jobs may have side effects*. Two infrastructure failures in a row put a machine in a short cooldown.
- **Link failure at start.** A job whose machine's link fails as it starts (its worker restarting to update, say) never ran, so it goes back to the queue under its own id and place, waits for the machine to reconnect, or starts elsewhere first. Only after 3 such trips within 3 minutes is it lost.
- **Slow to start.** A placed job shows as `starting` until its command runs. If that takes more than 30 seconds after its files are on the machine, for example because the machine has no processor time to give, the job goes back to the queue, counted as neither failure nor retry, and runs on another machine. It stays when no other machine can take it. The machine it left can't start it later: right before a command starts, its worker asks the coordinator, which gives each attempt one answer, and none after it took the job back. A worker that can't reach the coordinator at that moment waits, for up to 10 minutes. `takt fleet set --start-limit 2m` changes the limit, and `off` lets a job wait. Fetching the files has no limit but the job's timeout, and a `--here` job neither asks nor leaves.
- **No room on the disk.** Right before a job starts, its worker looks at the disk once more, and tidies it if it is short. With less than 10% free after that, nothing starts: the job goes back to the queue, counted as neither failure nor retry, and runs on another machine, while this one gets no job until it has room. When a full disk is all that is left to wait for, and no job runs there, only a person can end the wait: `takt run` stops waiting, names the machine and its disk, and exits 75.
- **Lid closed.** When a Windows laptop's lid closes, its worker lets Windows sleep and tells the coordinator, which puts its running jobs back in the queue under the same id, counted as neither failure nor retry, and places nothing there until the lid opens.
- **Going to sleep.** A Linux worker hears from logind that its machine is about to sleep (a closed lid, a suspend from a menu) and tells the coordinator first, holding the sleep off for the moment that takes. Its running jobs go back to the queue at once, counted as neither failure nor retry, and the machine takes nothing until it wakes. This needs systemd 257 or later.
- **Machine gone offline.** A machine whose link drops without a word (it slept without saying so, or lost its network) keeps its running jobs for 2 minutes, which covers a network blip or its worker restarting to update: if it reconnects in time, Takt attaches to them again and they finish there. Meanwhile the dashboard shows them as waiting (*laptop went offline at 21:36; back to the queue at 21:38 unless it reconnects*), not as holding room. After that they go back to the queue, counted as neither failure nor retry, and run elsewhere (a `--here` job ends as lost instead, as above). Whatever is left of their run there is stopped once the machine connects again.
- **Drain.** Turning **Run jobs here** off on a machine stops its jobs and puts them back in the queue under the same id, counted as neither failure nor retry. `takt machine drain MACHINE` is the gentle way: the machine takes no new job, and the ones running there finish. With `--remove`, Takt then removes it from the fleet, as `takt remove` does. `takt drain` stops new placements on every machine so the coordinator can restart.
- **Ownership.** If the agent that ran `takt run` goes away, its job is cancelled. `takt run --detach` jobs keep running on their own. On the coordinator's machine Takt sees the command end. A `takt run` on another computer says every 5 seconds that it still waits, and once nobody has waited for its job for 60 seconds while that computer's worker is connected, the job ends as cancelled: one in the queue never starts, and with `--rerun before-start` or `never` a starting or running one is stopped too. With `always`, a job that is on a machine finishes there. Any `takt wait` for the job keeps it. A shorter network cut ends nothing, and after a coordinator restart the 60 seconds start over. A `takt run` that comes back too late says so, with exit code 75 if a `before-start` or `never` job never started.
- **A caller's computer that sleeps.** When the worker of the computer that `takt run` is on is gone too, the computer sleeps or has no network, and its `takt run` probably comes back. Its jobs go on for 30 minutes, or the time set with `takt fleet set --caller-lease 2h`: running jobs run, and queued ones keep their place and start when their turn comes, whatever their `--rerun`. Back in time, `takt run` gets the result with its output and files as if it had been there all along. If only the computer comes back, the job ends 60 seconds later. A computer whose worker isn't running counts as asleep, since nothing tells that its `takt run` ended.
- **A coordinator that stays away.** `takt run`, `takt wait` and `takt logs -f` wait through a restart, an update or a network cut. After 10 seconds without the coordinator they say so on stderr, once. After 30 minutes without a single answer they stop waiting and exit 76, with the job's ID: it may have run, or may still run, and `takt wait ID` has its result once the coordinator is back. They never run the job again or run it in place. One answer starts the time over, and time in which this computer sleeps isn't counted. `TAKT_COORDINATOR_GONE_AFTER=2h` in their environment sets another time. The job doesn't notice: one that runs goes on, and to the coordinator that comes back it is a job whose `takt run` ended.

### Jobs that must not run twice

Everything above starts a job again under its own id, which is right for a build or a test and wrong for a job that publishes, pays or migrates. `--rerun` (`rerun` in `takt.yml` and over MCP) says what a job allows:

| Policy | Meaning |
| :--- | :--- |
| `always` | Takt may start it again after any of the above. The default. |
| `before-start` | Takt may start it again only while nothing of it has run. |
| `never` | One attempt, even if nothing of it ran. A machine that turned the job down before it started, for a missing program or a full disk, doesn't count as one. |

A job has started once the first process its project controls may have: preparing its image or installing its tools counts, fetching its commit does not. From then on a `before-start` job is never started again, whatever happens to its machine, its worker, the coordinator or the network. It ends as **interrupted**, with exit code 76 and a reason that says what stopped it. That is no failure of the job: look at what it did, then run it again yourself.

Two records make sure of it. The coordinator writes down, on disk, that it gave an attempt to a machine before it sends it, and gives a job no second permission while the first may have been used. The worker writes down that the attempt launches before it runs anything of the project, and only one runner can. To take an attempt back, the coordinator asks that worker to void it: a voided attempt can't launch, even if its start arrives late, and only then may the job run elsewhere. A machine that doesn't answer proves nothing, so the job isn't started again.

A job that shares an identical job's run ([in-flight deduplication](#not-wasting-work)) shares its one start too, and only with jobs of the same policy. A `takt run` whose submit got no answer asks again with the same job id, so it is queued once.

A `takt run` that gives up on such a job says for sure whether it ran. Exit code 75, when only a person could end the wait or the coordinator heard nothing from `takt run` for [too long](#rescheduling), means that the job was taken out of the queue, never started and never will, so the caller may run the command another way. If the job got a machine in that moment, `takt run` keeps following it. Ctrl+C and SIGTERM stop the job and say whether it had started. When the coordinator can't confirm it within 30 seconds, or the machine can't, the exit code is 76, with the job's id: it may have started, or may still run. `takt wait` never takes a job out of the queue.

`takt fleet set --rerun-default before-start` changes the default for jobs that name no policy.

## Not wasting work

- **Fail-fast groups.** When a job in a `--group` fails, the group's other jobs are cancelled on every machine.
- **In-flight deduplication.** An identical job already queued or running is joined instead of run twice: the same snapshot (uncommitted and untracked files included), command, subdirectory, features, environment, artifact patterns and `--with` snapshots. The joined job names the run it joined, gets its result, and gets its artifacts in its own checkout. If that run is cancelled, it runs on its own. `--no-cache` opts out.

`takt status` reports wasted machine-hours by cause, and submit-to-result latency at p50 and p90.

## Prior art

| From | Takt borrows | Takt leaves out |
| :--- | :--- | :--- |
| [Borg](https://doi.org/10.1145/2741948.2741964), [Kubernetes](https://kubernetes.io/docs/concepts/scheduling-eviction/scheduling-framework/) | filter then score, reservations vs limits, compressible CPU, image locality | preemption by priority, the plugin framework |
| [Nomad](https://developer.hashicorp.com/nomad/docs/job-specification/constraint) | one Go binary, workers that dial in, constraints, spread | Raft, Serf, placement by declared asks only |
| [HTCondor](https://htcondor.readthedocs.io/en/latest/concepts-overview/matchmaking-with-classads.html) | probed machine features matched against job needs | the ClassAd language |
| [Slurm](https://slurm.schedmd.com/priority_multifactor.html) | multi-resource accounting, priority classes | backfill, fair-share trees |
| [Sparrow](https://cs.stanford.edu/~matei/papers/2013/sosp_sparrow.pdf) | late binding | random probing |
| [Bazel remote execution](https://github.com/bazelbuild/remote-apis) | in-flight deduplication | hermetic action caching |
| [Zuul](https://zuul-ci.org/docs/zuul/latest/gating.html), merge queues | fail-fast groups | rebasing inside the scheduler |

## Reproducing the scheduler benchmarks

Run the planner benchmark and the fixed workload replay with Go.

```sh
takt run --name "Takt scheduler benchmarks" -- go test ./internal/sched -run '^TestAdmissionReplay$' -bench '^BenchmarkPlan$' -benchmem -count 3 -v
```

On an AMD Ryzen 9 9900X, the median planning times from three runs were
36 µs for 8 jobs on 3 hosts, 484 µs for 64 on 6, and 4.88 ms for 256 on 16.
Each iteration calls the real planner on a synthetic queue of portable jobs.
This measures elapsed time spent planning a batch. Network, checkout and startup
time are outside the benchmark.

The replay submits 48 identical one-core jobs together to one 24-core host
with 128 GiB of RAM, 120 GiB available. Each requests 16 GiB and takes ten
minutes. The planner runs every simulated minute. The only change between
each pair of runs is whether the scheduler receives memory measurements.

| Actual use per job | Reservation only, jobs/hour | Measured, jobs/hour | Reservation only, p95 wait | Measured, p95 wait |
| :--- | ---: | ---: | ---: | ---: |
| 4 GiB | 48 | 57.6 | 50 min | 40 min |
| 8 GiB | 48 | 48 | 50 min | 45 min |
| 16 GiB | 48* | 41.1 | 50 min* | 60 min |

At 16 GiB the reservation-only run scheduled 128 GiB against 120 GiB
available. The starred results assume all those jobs survive. Measured
admission peaked at 112 GiB. This model does not simulate contention, kills,
retries, changing memory use or cache effects. A fleet throughput claim
would need real workloads and repeated trials.
