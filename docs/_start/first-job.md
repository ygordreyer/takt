---
layout: default
title: Your first job
nav_order: 3
description: Run a build or a test suite through Takt, see where it ran and what it used, and name it in takt.yml.
---

# Your first job

Run this from a Git project with a `.devcontainer/` or a `Dockerfile`. See [No image yet?](#no-image-yet) for projects without one.

```sh
takt run --name "webapp: tests" -- bin/rails test
```

Takt snapshots your checkout, uncommitted changes included, and runs the command in the project's image on whichever machine has the most room. `takt run` streams the log, then prints what the job used and exits with its code:

```text
takt: 20261201-142210-8c1f3a2e done (exit 0; used 3.1G of 8G asked, 4.7 of 6 cores, 1m36s, [ship 0.4s, checkout 0.9s, run 1m35s] on build-box)
```

## Watch the job run

Open the [job dashboard]({{ '/dashboard/' | relative_url }}) at `http://127.0.0.1:7742` on the coordinator or choose **Fleet** in the [Herdr sidebar]({{ '/herdr-panels/' | relative_url }}). Select the job to see who requested it and what it uses. If it’s queued, expand it to see why it’s waiting.

When it finishes, look in **Event log** for the result. In a terminal, `takt status` shows running and queued jobs.

## Say what it needs

Never name a machine. Say what the job needs, and Takt finds one:

```sh
takt run --name "ios: tests" --feature xcode -- xcodebuild test
takt run --name "cli: windows" --feature windows -- cargo test
takt run --name "video: render" --feature nvenc --gpu-mem 8000 -- script/render
```

Leave out `--mem` and `--cores` for a job you run often: Takt sizes it from its past runs. `--priority P0` to `P3` sets its class; `P1` is the default.

## Reach a port it opens

`--forward` brings a port the job listens on to `127.0.0.1` of your machine while the job runs:

```sh
takt run --forward 3000 --isolation native -- npm run dev
takt forward 20261203-142210-8c1f3a2e 5432
```

Takt prints the address once the job listens. The second form is for a job that already runs.

- **Two jobs can both want port 3000.** Declare it with `--forward` and have the job listen on `$PORT` (the first port you declare) or `$TAKT_PORT_3000`. Takt gives the job another port when 3000 is taken on its machine. On yours it takes the next free one, and says which.
- **Connections survive a drop.** An open database connection waits while your network, the worker's or the coordinator is away, for up to 10 minutes, and loses nothing. A restart of the worker's Takt breaks it.
- **Only the machine that submitted the job reaches it.** Any program or account on that machine can connect to `127.0.0.1`, as with a server you run there.
- **Native jobs only.** Ports of jobs in containers and VMs aren't forwarded.

The worker opens no port to the network: the connection goes over the links it already has.

## Name it

Put the jobs a project runs again and again in a [`takt.yml`](/takt-yml/), then run them by name:

```yaml
jobs:
  test: { run: bin/rails test, mem: 6G }
  ios:  { run: xcodebuild test, runs-on: [darwin, xcode] }
```

```sh
takt run test
```

`takt init` writes a commented `takt.yml` for the project.

## No image yet?

Without a devcontainer, Dockerfile or configured image, portable projects need a Linux worker with an offline MXC sandbox. Run `takt capabilities` to check availability. See [Project images](/images/).

Next: [Use Takt with agents](/agents/).
