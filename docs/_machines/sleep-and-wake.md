---
layout: default
title: Sleep and wake machines
nav_order: 3
description: Let idle machines sleep and wake them with Wake-on-LAN for work, keep using a machine while it builds, or take it out of use.
---

# Sleep and wake machines

## Auto-sleep

```sh
takt machine set build-box --auto-sleep on
takt sleep build-box
takt wake build-box
```

With auto-sleep on, a machine sleeps after 10 minutes without jobs, when nothing queued could run on it. To change how long one machine waits, from 1 minute to 24 hours:

```sh
takt machine set build-box --auto-sleep-after 30m
takt machine set build-box --auto-sleep-after default
```

It stays set while auto-sleep is off. When queued work has no room on an awake machine without overcommitting it, the coordinator sends a Wake-on-LAN packet and holds the job for that machine for up to 3 minutes.

Packets don't cross routers, so another awake machine on the same network sends them. A machine that doesn't come back after 3 tries is marked **won't wake**, and jobs only it can run wait until it connects again. Wake-on-LAN on laptops that use Modern Standby isn't verified yet.

### What setup changes

Installing Takt for the whole machine makes auto-sleep possible on a worker, and leaves it off until you turn it on. The plan the installer shows before asking for a password says so.

- **Linux:** a polkit rule (`/etc/polkit-1/rules.d/50-takt-suspend.rules`) that lets Takt's worker suspend the machine without a password, and Wake-on-LAN for magic packets on the wired card that reaches the LAN. NetworkManager's connection keeps it on, changed without reconnecting. Without NetworkManager, the worker's service sets it again at every start.
- **macOS:** "Wake for network access" (`pmset womp 1`), on a Mac with built-in Ethernet only. A laptop gets it on the charger only, so it doesn't drain the battery.
- **Windows:** nothing.

It changes nothing on the coordinator's machine, which never sleeps. `takt system repair`, which runs at every start of the worker and every update, puts these back where they went missing. `takt uninstall` removes the rule and puts each setting back to what setup found, and says what it did.

A per-user install has no administrator, so it changes nothing: the dashboard shows the commands to run instead.

### On the dashboard

Where auto-sleep works, a machine has an **Auto-sleep** toggle, and its ⋯ menu says after how long it sleeps, which you can change there. Where something only you can fix stops it, such as the cable in a USB adapter instead of the built-in port, or Wake-on-LAN off in the firmware, the Auto-sleep button is dashed, and opens what to do. Where nothing can make a machine sleep and wake, such as a Mac without built-in Ethernet, a virtual machine or the coordinator's machine, it has no Auto-sleep at all, and its ⋯ menu says why. Such a machine runs jobs either way. Takt never sleeps a machine running jobs.

## A Windows PC between jobs

A Windows worker keeps the PC awake while it runs any job. Between jobs, Windows' own power plan decides, and out of the box it sleeps a PC after 15 minutes idle, even plugged in, which takes it out of the fleet until someone wakes it. The machine's card then has a note that says so. To keep the PC in the fleet, set sleep when plugged in to Never in Settings, System, Power, or run:

```powershell
powercfg /change standby-timeout-ac 0
```

## Closing a laptop's lid

Closing the lid always wins over Takt's jobs. A Windows worker keeps the machine awake while it runs jobs, and lets go the moment the lid closes, so Windows does what its lid action says.

The jobs running there go back to the queue at once under the same ID, uncounted as failures or retries, and run elsewhere. The machine shows **asleep since 14:05 (lid closed)**, takes no jobs, and Takt doesn't wake it until the lid opens again. A lid action of "Do nothing" (a laptop docked with its lid shut) keeps its jobs running. Linux and macOS workers never hold a closed lid open, so those laptops sleep as they always do.

A Linux worker tells the coordinator just before its machine sleeps, for any reason (systemd 257 or later), so its jobs move to another machine at once and it shows **asleep** until it wakes. A machine that sleeps without a word, such as a Mac, drops off the network: its jobs move once it has been gone for 2 minutes.

## Interactive mode

```sh
takt machine set laptop --interactive on
```

For a machine someone is using. Takt keeps 2 cores (1 on a machine with 4 or fewer) and 4 GB of memory free for the person, stops starting jobs sooner as its CPU fills, and runs its jobs at the lowest CPU and IO priority. It's on by default on laptops.

It takes effect at once, for running jobs too, and the command says what became of them:

- **macOS:** every process of a native job goes to the background state (what `taskpolicy -b` sets) and back.
- **Windows:** a native job's Job Object gets the lowest CPU weight, and loses it again.
- **Linux:** the systemd slices the jobs run in get the lowest weights, and theirs back. Without systemd, running jobs get nice 19, which only a privileged user can take back: they keep it until they end.

A job that already runs in a macOS or Windows VM, or in a container on those systems, keeps the priority it started with.

To keep more or less on one machine, here or in its ⋯ menu on the dashboard:

```sh
takt machine set laptop --interactive-cores 4 --interactive-mem 8G
takt machine set laptop --interactive-cores default --interactive-mem default
```

Cores go from 1 to all but one of the machine's, memory from 1 GB to all but 1 GB of it. Both stay set while Interactive mode is off.

On Linux, container jobs yield too after a one-time setup that `takt status` prints:

```sh
sudo takt machine setup-interactive --user $USER
```

## Take a machine out of use

```sh
takt machine set laptop --jobs off
takt machine set laptop --jobs on
```

Or turn **Run jobs here** off in its ⋯ menu on the dashboard. Its running jobs go back to the queue under the same id, uncounted as failures, and run elsewhere. `takt status` and the dashboard say **jobs off**: Takt runs nothing there and never wakes it until someone turns Run jobs here on again.

Jobs off means someone may be using the machine, so auto-sleep, if on, waits for them: a Mac sleeps once nobody has touched it, or been logged in remotely, for its auto-sleep time. Linux and Windows workers can't tell yet, so such a machine stays awake.

## Finish running jobs before maintenance

```sh
takt machine drain build-box
takt machine drain build-box --cancel
```

A draining worker finishes its current jobs. It takes no new jobs and Takt leaves its power alone. The Fleet dashboard shows **draining**. Use **Run jobs here** to resume, or use `--cancel` to end the drain while preserving a separate jobs-off setting.

To retire a worker, run `takt machine drain build-box --remove`. Once the last job finishes, Takt revokes the worker credentials and removes it from the fleet. If the machine is idle this can happen immediately. Removal leaves the cloud instance and its billing in your hands.

## Use a cloud machine for overflow

Join a worker once and let it connect so Takt knows which jobs it can run. Install the provider CLI on the coordinator. Give the coordinator account permission to start and stop just that instance. Test both commands as that account first. Keep credentials in the CLI's own profile or use a workload identity. The commands themselves are saved in the coordinator database.

On the coordinator, set both commands together. A shared Windows coordinator cannot verify the caller’s administrator identity for this operation. Use a per-user coordinator there. On a shared Unix installation, use `sudo takt machine set` or run as the service account.

```sh
takt machine set burst-1 \
  --wake-command 'gcloud compute instances start burst-1 --zone europe-west4-a' \
  --sleep-command 'gcloud compute instances stop burst-1 --zone europe-west4-a'
```

This enables auto-sleep. Takt tries your regular workers first, including waking a sleeping machine that fits. If they cannot take the job, the scheduler can select an overflow worker. A successful start still has to bring the worker online. Takt runs a stop command after the idle period, which defaults to ten minutes. Use `takt machine set burst-1 --auto-sleep-after 5m` to change it.

The coordinator runs each command through its shell with a two-minute timeout. Use repeatable commands that return promptly. A failed command appears in the event log without the command text or provider output. Check your provider console after a failed stop or a start that never reconnects. Takt cannot safely stop a disconnected machine. Stopping compute may leave storage, addresses and other resources billable. A spot worker must retain its identity and reconnect after interruption.

### Provider examples

Replace the example IDs, names, zones and app names. Check the provider's rules for your instance type and plan.

| Provider | Wake command | Sleep command |
|---|---|---|
| [AWS EC2](https://docs.aws.amazon.com/cli/latest/reference/ec2/stop-instances.html) | `aws ec2 start-instances --instance-ids i-EXAMPLE` | `aws ec2 stop-instances --instance-ids i-EXAMPLE` |
| [Google Cloud](https://cloud.google.com/compute/docs/instances/stop-start-instance) | `gcloud compute instances start burst-1 --zone europe-west4-a` | `gcloud compute instances stop burst-1 --zone europe-west4-a` |
| [Azure](https://learn.microsoft.com/en-us/azure/virtual-machines/linux/cli-manage) | `az vm start -g GROUP -n burst-1` | `az vm deallocate -g GROUP -n burst-1` |
| [Scaleway](https://www.scaleway.com/en/docs/instances/api-cli/creating-managing-instances-with-cliv2/) | `scw instance server start ID` | `scw instance server stop ID` |
| [Exoscale](https://community.exoscale.com/reference/cli/exo/compute/instance/stop/) | `exo compute instance start burst-1` | `exo compute instance stop burst-1` |
| [OVHcloud with OpenStack](https://docs.openstack.org/python-openstackclient/latest/cli/command-objects/server.html) | `openstack server unshelve ID` | `openstack server shelve ID` |
| [Fly.io](https://fly.io/docs/flyctl/machine-start/) | `fly machine start ID -a APP` | `fly machine stop ID -a APP` |

For [Hetzner](https://docs.hetzner.com/cloud/billing/faq/) and [DigitalOcean](https://docs.digitalocean.com/products/snapshots/how-to/snapshot-droplets/), powering off leaves the server allocated. If you need to release it, configure your own start and stop scripts, for example `--wake-command /opt/burst/restore --sleep-command /opt/burst/archive`. The archive script must verify a complete snapshot before deleting anything. Restore exactly one worker with the same identity and protect the snapshot like a credential. Takt never creates or deletes instances on its own.

To disable command power and auto-sleep, clear both settings together.

```sh
takt machine set burst-1 --wake-command '' --sleep-command ''
```
