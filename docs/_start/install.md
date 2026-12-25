---
layout: default
title: Install Takt
nav_order: 2
permalink: /installing/
redirect_from:
  - /install-and-quickstart/
description: Install Takt on each machine; the first starts your fleet, the next ones find it and join once you approve them.
---

# Install Takt

## Quickstart

1. Run the installer:

   {% capture box %}{% include takt/install_box.html class="tk-install-platforms" %}{% endcapture %}{{ box | strip_newlines }}

   On Debian, Ubuntu, Fedora, RHEL, openSUSE, Arch and the distributions built on them, it adds Takt's signed package repository and installs the `takt` package, which brings Docker, Git and bubblewrap. On a Mac it uses Homebrew, or the release archive without it. On NixOS it installs nothing and prints the lines for your configuration ([Nix](#nix)). It prints each command as it runs it, and `--dry-run` prints them and changes nothing.

2. Join or start. It looks for a fleet on your network and tailnet, and asks one question: join the fleet it found, or start a new one here. Joining shows a code to approve on the coordinator.

3. It runs a first job here, then says what to run next:

   ```text
   ✓ First job ran here in 1.4s

   Takt is ready on build-box. Its dashboard: http://127.0.0.1:7742

   Next:
     takt status         see the fleet
     takt doctor         check this machine
     takt join-command   add another machine
   ```

4. Start a new Claude Code or Codex session. Open ones don't know about Takt yet. In Codex, open `/hooks` and trust Takt's hooks; the installer reminds you while they aren't trusted.

You can stop here with one machine. Open the [dashboard]({{ '/dashboard/' | relative_url }}) to watch your first build or try `takt panel --demo` to explore Fleet and Accounts with sample data.

To add another machine, run the same installer there, or `takt join <host>` from here. See [Add machines](/add-machines/). Your own first job: [Your first job](/first-job/).

Each project needs an image, a `.devcontainer/` or a `Dockerfile`, for its jobs to run on any of your machines. Your agent adds one when a project has none: see [Project images](/images/).

## Requirements

| | Linux | macOS | Windows |
| :--- | :--- | :--- | :--- |
| Takt itself | x86_64 or arm64 | Apple silicon | Windows 10 or 11, x86_64 or arm64 |
| Container jobs | Docker with buildx; Compose for projects that use it | Takt's Linux VM | WSL 2 (Windows 10 version 2004 or later), installed once by an administrator; off until you turn it on |
| macOS VMs | | Apple silicon, at most two at a time | |
| Windows VMs | x86_64 with KVM, libvirt, QEMU and OVMF; off until you turn it on | | x86_64 with QEMU and the Windows Hypervisor Platform; Windows 11 Home works |
| Native Windows jobs | | | Git for Windows, which Takt installs with winget |
| Install for the whole machine | systemd | `--whole-machine`: Linux container jobs only | an administrator, once |
| Agent sessions protected | systemd with cgroup v2; systemd-oomd recommended | | |
| Disk | | Optional VM images cost about 3 GB for Linux and 71 GB for macOS with Xcode | |

Building the Windows image needs 60 GB free on the machine that builds it, and a project's own Windows image 40 GB. An Intel Mac isn't tested. Release trials install Takt on Debian and Fedora, in a fresh macOS VM and in a fresh Windows 11 VM.

## Other ways to install

| Where | Command |
| :--- | :--- |
| Homebrew | `brew install crmne/tap/takt` |
| Arch (AUR) | `yay -S takt-bin` |
| NixOS, nix-darwin, Nix | the flake `github:crmne/takt`: [below](#nix) |
| Debian, Ubuntu, Fedora, openSUSE, Arch | the package repository, by hand: [below](#other-linux) |
| Windows | the `.msi` files on the [releases page](https://github.com/crmne/takt/releases) |

A package installs the program only. Then `takt install-wizard` joins a fleet or starts one, as the installer does.

## What the installer does

1. **Installs Takt for the whole machine.** On Linux and Windows, Takt runs as a service that starts at boot with nobody logged in. On Linux your password for `sudo` is the only interruption. On Windows the installer lists what its administrator step does, then shows a User Account Control prompt, which may open behind the window as a flashing shield on the taskbar; if nobody approves it within 5 minutes, the installer stops, changes nothing, and says how to try again. On a Mac it installs for you, since macOS VMs run only from a login; `--whole-machine` runs it from boot instead, for Linux container jobs only.
2. **Asks: join or start?** It looks for a fleet on your network and your tailnet, and offers to join one, to start a new fleet here, or to take a join code.
3. **Waits for approval.** Joining shows a short code, like `K7P-4QX`. Approve it on the coordinator's dashboard, or there with `takt approve K7P-4QX`, after checking it's the code this machine shows. Requests expire after 15 minutes. If the fleet has a machine by this name already, it asks for another.
4. **Sets up this machine** with its host name, running the fleet's jobs, and Interactive mode when Takt finds someone uses it (laptops). Auto-sleep stays off until you turn it on; see [Sleep and wake](/sleep-and-wake/#what-setup-changes). `takt machine set` changes any of these later.
5. **Teaches your coding agents** to use Takt when it finds any. With none, `takt skill install` adds the skill later. See [Use Takt with agents](/agents/).

Flags change the defaults: `--name <name>`, `--no-agents`, and `--no-wizard` to install the program only.

Starting a fleet makes this machine the coordinator. On a whole-machine install, an account of its own, `takt`, runs the services and the jobs; see [Run Takt safely](/safety/#the-takt-account). The dashboard is at `http://127.0.0.1:7742`.

### Without questions

For scripts and agents:

```sh
curl -fsSL https://takt.now/install | sh -s -- --coordinator --yes     # start a fleet here
curl -fsSL https://takt.now/install | sh -s -- --fleet <name> --yes    # join the fleet found here
curl -fsSL https://takt.now/install | sh -s -- --join <code>           # join with a code from takt join-command
```

## Linux notes

For a per-user installation on Linux, download the [release binary](https://github.com/crmne/takt/releases/latest) for your architecture, place it on your PATH as `takt` and run `takt setup --user` as your login user. The shell installer sets up a machine service and does not accept `--user`.


The `takt` package depends on Docker, Git and bubblewrap, and recommends buildx and Compose, so the installer brings them (Debian 12 has no buildx package: install Docker's own there), and starts Docker where it isn't running (Fedora, openSUSE and Arch don't start it). Docker's own packages (`docker-ce` with its buildx and compose plugins) satisfy it too. On Arch the installer upgrades the system with Takt (`pacman -Syu`), as Arch expects; on Omarchy, which wants its own update command for that, it installs Takt alone.

| Situation | What to know |
| :--- | :--- |
| RHEL and its rebuilds | They have no Docker of their own: add [Docker's repository](https://docs.docker.com/engine/install/rhel/) first, and the installer uses `docker-ce`. |
| Another distribution | The installer stops without changing anything and points here: install by hand, [below](#other-linux). |
| Fedora | Fedora's Docker package is `moby-engine`. With SELinux on, Takt gives the folders it shares with containers Docker's shared label (the `z` option). |
| No git | Jobs reach a machine as git snapshots, so one without git (Fedora and Arch cloud images) needs setup until it has it; `takt status` shows the command. |
| A firewall on the coordinator | Other machines dial the coordinator on TCP 7743. When firewalld or ufw is on, starting a fleet opens that port, and only it, and the uninstall closes it again. With another firewall, allow TCP 7743 yourself. |
| Ubuntu Server | It doesn't run systemd-oomd. Install it with `sudo apt install systemd-oomd` so jobs stop before agent sessions when memory runs short. |
| Rootless Docker | Jobs run, but the containers a `--here` job starts don't count toward its memory. See [Run Takt safely](/safety/#containers-a---here-job-starts). |
| No systemd | Takt's services don't start by themselves: run `takt serve` and `takt worker serve` yourself. |
| cgroup v1 | Takt warns that agent sessions' memory guarantees may not apply. |

### Other Linux

The installer adds one package repository, `https://pkgs.plenty.is`, signed by the key `B0B9 5BF2 B3E8 8339 9AD4 0821 0F7B 5D50 F63E 25E8`. To do the same by hand:

```sh
# Debian, Ubuntu
curl -fsSL https://pkgs.plenty.is/apt/plenty.gpg | sudo tee /etc/apt/keyrings/plenty.gpg >/dev/null
printf 'Types: deb\nURIs: https://pkgs.plenty.is/apt\nSuites: stable\nComponents: main\nSigned-By: /etc/apt/keyrings/plenty.gpg\n' | sudo tee /etc/apt/sources.list.d/plenty.sources
sudo apt update && sudo apt install takt

# Fedora, RHEL
sudo curl -fsSL https://pkgs.plenty.is/rpm/plenty.repo -o /etc/yum.repos.d/plenty.repo
sudo dnf install takt

# openSUSE
curl -fsSL https://pkgs.plenty.is/rpm/plenty.asc -o plenty.asc && sudo rpm --import plenty.asc
sudo zypper addrepo --refresh --gpgcheck-allow-unsigned-package https://pkgs.plenty.is/rpm plenty
sudo zypper install takt

# Arch
curl -fsSL https://pkgs.plenty.is/arch/plenty.asc | sudo pacman-key --add -
sudo pacman-key --lsign-key B0B95BF2B3E883399AD408210F7B5D50F63E25E8
printf '\n[plenty]\nSigLevel = Required\nServer = https://pkgs.plenty.is/arch/$arch\n' | sudo tee -a /etc/pacman.conf
sudo pacman -Syu takt
```

Check the key's fingerprint before you trust it: `gpg --show-keys <file>`.

Elsewhere, take the archive for your machine from the [releases page](https://github.com/crmne/takt/releases/latest), check it against `checksums.txt`, and put `takt` in `/usr/local/bin`. Install Docker with buildx, and git, then run `takt install-wizard`. Nothing updates it: run these steps again for a new release.

## macOS notes

| Situation | What to know |
| :--- | :--- |
| Where `takt` goes | With Homebrew, Homebrew's own folder; without it, `/usr/local/bin`, which takes your password once. Every shell finds it in either. |
| Apple's Command Line Tools | Jobs get their code with git, which a Mac has once the Command Line Tools are in. The installer and the join line install them before the worker starts, with one sudo prompt. Without a terminal to ask on (a join line over plain SSH), the line says to run `xcode-select --install` at the Mac's screen, or `sudo takt system command-line-tools` in a terminal there; the Mac takes jobs once they are in. |
| Local network | Once Takt's services start, macOS asks whether "takt" may find devices on local networks, with Don't Allow selected. Answer Allow: without it this Mac can't find or reach your fleet. To change it later, use System Settings > Privacy & Security > Local Network; `takt doctor` says when it's off. |
| Running in the background | macOS notes that "takt" can run in the background. That is Takt's coordinator and worker, which start at your login; System Settings > General > Login Items & Extensions lists them. |
| Downloads | A new per-user Mac skips macOS VM downloads. Use the bundled MXC sandbox for automatic macOS jobs or request native execution explicitly for trusted jobs. The optional Linux VM for containers downloads about 3 GB when enabled. Enabling isolated macOS jobs with `takt machine set <name> --macos on` adds one macOS image with Xcode (about 71 GB). See [Mac execution modes](/windows-and-macos/#macos). |
| A Mac that is itself a VM | Without nested virtualization it can still run native macOS jobs and `--here` commands. It cannot run containers or macOS VMs. |

## Windows notes

| Situation | What to know |
| :--- | :--- |
| What it asks | Before the User Account Control prompt, the installer lists everything its administrator step does: the `takt` account and services, the firewall rules (TCP 7743 and UDP 5353), Git for Windows, QEMU, WSL 2 and the Virtual Machine Platform, the wake settings, and a restart of Windows when those need one. What it can't install there, such as QEMU on a Windows without winget, it names with where to get it. The installer looks for a fleet through Windows' own network discovery, so Windows Firewall doesn't ask about `takt.exe`. If it ever does, allow it on private networks only. |
| Git for Windows | Jobs get their code with it. Setup installs it for the whole machine with `winget install --id Git.Git -e --scope machine --source winget`, before Takt's services start. Windows gives a service the PATH it had at boot, so Takt looks for git in the PATH Windows has now and in `%ProgramFiles%\Git\cmd` too: Git installed later works without a restart. When that fails, the summary says Takt isn't ready and gives that command to run in PowerShell as administrator; `takt doctor` and `takt status` give it too. |
| QEMU | It runs Windows VMs. Setup installs it with winget (Scoop, for you alone). With neither, as on a fresh Windows that has no winget yet, setup says so and leaves it out: install QEMU for Windows from <https://qemu.weilnetz.de/w64/>. |
| Restart | WSL 2 and the Windows Hypervisor Platform work after one restart of Windows. The summary says so when one is due; until then `takt status` and `takt doctor` say what waits for it, and the worker checks again after it. When WSL's own installer can't install WSL, setup turns its Windows features on and installs WSL with winget. Only when that fails too does the summary add one step for after the restart: run `wsl --update` in PowerShell as administrator, which Takt can't do for you. |
| Firewall | A coordinator on Windows opens TCP 7743, and UDP 5353 so your other machines' installers find it, on private networks only. On a network Windows calls Public (its default for a new network), your other machines can't reach the coordinator: the installer says how to make it private, or to allow the ports there too, and its summary's Next steps say it again. |
| A first job | Takt runs as its own account, which can't act as you in your folders, so `--here` jobs don't run there. Run your first job from a Git project with a development image or a suitable MXC or VM runner. To run `--here` jobs, install Takt for you alone instead: `takt uninstall`, then in PowerShell `$env:TAKT_USER=1; irm https://takt.now/install.ps1 \| iex`. The refusal says the same. |
| Wake-on-LAN | Where no network adapter can wake the machine (a VM, Wi-Fi only), setup says so, and Takt won't put it to sleep when idle. |

## Update Takt

Update the coordinator's machine. The workers follow it.

On Linux, Takt updates with the rest of the system (`apt upgrade`, `dnf upgrade`, `zypper update`, `pacman -Syu`). Elsewhere, run the installer again on the coordinator's machine. Takt updates where its services run, restarts them, and keeps their settings:

```text
Updated Takt 0.1.0 → 0.1.1 on build-box. Workers on other machines follow within a minute.
```

### Pre-releases

A pre-release (a beta or a release candidate) is for trying what comes next. Nobody gets one without asking. On Linux, add the beta repository, which has every pre-release and every stable release:

```sh
curl -fsSL https://takt.now/install | sh -s -- --beta
```

From then on the machine's package manager offers the newest build of either kind, and a worker follows a coordinator that runs a pre-release. Run it on the coordinator's machine first, then on each Linux worker. A worker without the beta repository stays on its release and says so in `takt status`. On a Mac or Windows, download the pre-release from its [release page](https://github.com/crmne/takt/releases): Homebrew never has one.

To go back to stable releases only, remove the beta repository (`/etc/apt/sources.list.d/plenty-beta.sources`, `/etc/yum.repos.d/plenty-beta.repo`, or the `[plenty-beta]` section of `/etc/pacman.conf`). The machine keeps its build until the next stable release.

Running jobs keep running and reconnect. Any still away after two minutes go back to the queue. Each worker checks the coordinator's version every minute and moves to the coordinator's build. A machine that is only a worker follows its coordinator, so update the coordinator, not the worker.

## Nix

Takt's repository is a flake. Its package is the release's own build, and it has a module for NixOS and one for nix-darwin. On NixOS the installer installs nothing and prints these lines.

```nix
# flake.nix
inputs.takt.url = "github:crmne/takt";

# NixOS: system services under a takt account
imports = [ inputs.takt.nixosModules.takt ];
services.takt = {
  enable = true;
  settings.users = [ "alice" ];
  coordinator.enable = true; # on the machine that places the jobs
  worker.enable = true;      # on each machine that runs them
};

# nix-darwin: LaunchAgents of system.primaryUser
imports = [ inputs.takt.darwinModules.takt ];
services.takt = {
  enable = true;
  worker.enable = true;
};
```

`nix run github:crmne/takt` runs the CLI without installing it, and `nix profile install github:crmne/takt` installs it for you alone.

A worker joins once by hand, with the `takt worker join` line `takt join-command` prints for a machine with takt installed already: as the user it runs for on a per-user Mac, as root on NixOS and on a Mac with `wholeMachine`. The line carries every address the coordinator answers at in `--urls`, so the worker retries each one. As root it reads the token from a file with `--token-file FILE` and passes `--no-agents`, and the person runs `takt skill install` and then `takt herdr setup` after the join, so the coding agents are theirs and not root's and get the launchers that give each agent its own scratch folder and protection. [PACKAGING.md](https://github.com/crmne/takt/blob/main/PACKAGING.md#nix-flake) has the details.

Nix updates Takt: run `nix flake update takt` and rebuild. The flake follows the latest release.

How a worker moves to the coordinator's build depends on how Takt got onto it:

| Installed with | The worker updates by |
| --- | --- |
| apt, dnf, zypper or pacman, from `pkgs.plenty.is` | Asking that package manager for the coordinator's exact version: `apt-get install takt=<version>`, `dnf install takt-<version>`, `zypper install --oldpackage takt-<version>`, or `pacman -S takt` after refreshing pacman's copy of Takt's own repositories, and of no other, so nothing else on the machine is left half upgraded. Takt refreshes a repository only when pacman installs signed packages alone from it (`SigLevel = Required`, as the installer sets). A whole-machine install's worker asks root through its service; a worker that runs as you can't, and says what to run. |
| Homebrew (Mac) | `brew upgrade takt`, when Homebrew offers the coordinator's version. |
| The AUR's `takt-bin` | Nothing: your AUR helper updates it. |
| Nix | Nothing: `nix flake update takt`, then rebuild the machine's configuration. |
| Nothing else (a Mac without Homebrew, Windows) | Replacing itself with the coordinator's build. A release's build comes from its GitHub release and is checked against the release's signed checksums first. A machine on a release never moves to a pre-release on its own. |

To keep a machine on the build you put there, set `TAKT_NO_SELF_UPDATE=1` in the environment of its services. Takt then downloads no build, asks no package manager and never replaces its own program, on a coordinator, a worker or a client. When the versions differ, the machine's card, `takt status`, `takt doctor` and the worker's log say which two versions and what to install; the CLI says it on stderr. You update every machine yourself. A coordinator with it set also serves only the builds it has: put the other platforms' builds in its `bin` folder.

Takt never writes over a file a package manager owns. When a worker can't update (the repository doesn't have that version yet, the coordinator runs a pre-release and this machine doesn't read the beta repository, or nothing on the machine may run the package manager), it stays on its build, tries again within the hour, and `takt status`, `takt doctor` and the worker's log say why, with the command that updates it when there is one.

`takt doctor` also warns when an older `takt` comes before the package's `/usr/bin/takt` on your `PATH`.

## A worker without an install

`takt worker standalone` runs a worker in the foreground from one folder. It needs no administrator, installs no service, sets up no VM and no systemd slice, and touches no agent's settings.

```sh
takt worker standalone --dir ~/takt-worker --url URL --pin PIN --token-file FILE --name NAME
```

Take the URL, pin and token from the line `takt join-command` prints; `--token-file` keeps the token out of the process list, and the file goes once it is read. Later starts need only `--dir`. The folder holds the worker's credential, key, state, cache, job checkouts and, on Windows without a console, its log, `worker.log`. The program can live anywhere.

- It never updates itself: `TAKT_NO_SELF_UPDATE` is always on for it. Replace the program and start it again.
- It runs jobs natively, and on Linux in Docker where the account can use it. On Linux, native jobs still need `TAKT_LINUX_NATIVE=1`. Any VM setting from the coordinator changes nothing.
- Stopping it (Ctrl-C) leaves its running jobs alone. Start it again within two minutes and it takes them up; after that the coordinator gives them to another machine.
- Only one worker runs from a folder at a time. When the machine is removed from the fleet, it forgets its credential and exits; delete the folder to remove the rest.
- `TAKT_STANDALONE_DIR=FOLDER takt run ...` submits jobs as that machine.

On Windows, start `takt-worker.exe worker standalone ...`, with `takt.exe` beside it, from anything that has no console: neither it nor a job opens a window. `takt.exe worker standalone` in a terminal uses that terminal.

## Uninstall

```sh
takt uninstall
```

It removes Takt's services, folders and its own copies of the program (on Windows the installer's in `%LOCALAPPDATA%\takt\bin` too), your Takt settings, and the agent skills and MCP servers it added. On a worker it tells the coordinator to forget the machine. For a whole-machine install it asks before removing the `takt` account; on Windows it removes it unless you pass `--keep-account`, and asks for an administrator once, in one User Account Control prompt, as the installer does (none when you are one already). Windows features setup turned on, Git for Windows and QEMU stay, as other programs may use them.

`takt remove <machine>` on the coordinator forgets a machine and uninstalls its worker when it next connects.

<script src="{{ '/assets/js/takt-tabs.js' | relative_url }}" defer></script>
