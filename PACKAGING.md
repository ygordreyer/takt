# Packaging

A release is a `v*` tag on `main`; [`.github/workflows/release.yml`](.github/workflows/release.yml) does the rest. [`native-packages.yaml`](native-packages.yaml) is the packaging configuration for [native-packages](https://native-packages.dev), pinned at 0.16.1 there, in `native-packages.preview.yaml` and in both workflows (update them together; `packaging.yml` pins native-packages' reusable workflow by commit).

## Release

1. Write the release notes at `docs/releases/<version>.md` (`v0.2.0`: `docs/releases/0.2.0.md`) and commit them on `main`. The release workflow refuses a tag without them.
2. Tag the commit and push the tag: `git tag v0.2.0 && git push origin v0.2.0`.

The workflow then:

1. checks that the tag is on `main` and has its notes;
2. runs the tests and builds `takt` for Linux, macOS and Windows on amd64 and arm64 (`script/release-build`), each with what its archive holds;
3. signs the Windows programs and builds the Windows Installer packages (Windows signing, below);
4. signs and notarizes the macOS builds (macOS notarization, below);
5. publishes the GitHub release: the archives (`takt_<version>_<os>_<arch>.tar.gz`, `.zip` for Windows, from `script/release-archive`), the MSIs, `checksums.txt` and its signature `checksums.txt.sig` (Release key, below), with the notes as its description;
6. runs [`.github/workflows/packaging.yml`](.github/workflows/packaging.yml) on the run's own archives: native-packages builds the DEB, RPM, Arch and Alpine packages, attaches them, publishes the DEB, RPM and Arch packages to the signed apt, dnf and pacman repositories at `https://pkgs.plenty.is` (Package repositories, below), and pushes the AUR (`takt-bin`) and Homebrew (`crmne/homebrew-tap`) recipes from `packaging/arch/` and `packaging/homebrew/`. Its `nix` job then commits the flake's release data, `nix/release.json`, to `main` (Nix flake, below). Each destination publishes only when its repository variable is `true`: `PUBLISH_HOSTED`, `PUBLISH_AUR`, `PUBLISH_HOMEBREW`, `PUBLISH_NIX`.

## A build of your own

`script/release-private <dir>` builds the commit you have checked out for a fleet you run from your own fork, and publishes nothing: `takt` for `darwin/arm64`, `windows/amd64` and `linux/amd64` (name other targets after the directory), and `checksums.txt`. Check a copy with `shasum -a 256 -c checksums.txt` in that directory.

The version is the last tag and the commit, such as `0.4.1-beta.2+g8b2d1cf0a1b2`. It isn't a release, so no machine looks for it on GitHub. A coordinator still hands its own build to workers that run another one: set `TAKT_NO_SELF_UPDATE=1` on every machine to install each build yourself. Building the same commit with the same Go gives the same files.

The Linux and Windows programs link nothing dynamically but Windows' own libraries. macOS has no static programs: that one links the system's libraries only. None is signed or notarized, and none holds the MXC helpers.

## Bundled MXC

The **MXC packages** workflow checks unsigned builds without publishing on a manual run or a change to the adapter on main. The release workflow reuses it and runs `script/release-mxc` for each OS and architecture
using the locked crates.io dependencies in `integrations/mxc`. Linux uses
musl with vendored OpenSSL for MXC’s native TLS support. Install `musl-tools`
on Ubuntu to build locally. Windows statically links the C runtime and also
includes a small probe for the headless sandbox. Signing jobs sign the
Windows helpers and notarize the macOS helpers before embedding them in
Takt, then sign the outer programs as usual.

`script/release-build VERSION OUTPUT HELPERS OS/ARCH ...` reads each
adapter from `HELPERS/OS_ARCH/`. A missing adapter stops the tagged build.
Local Go-only package trials may omit the helpers. Verify the unpacked
release with `takt doctor --mxc` under a clean worker account without a
`TAKT_MXC` override.

## Package repositories

Machines install Takt from their package manager, from the signed repositories at `https://pkgs.plenty.is`, which Takt shares with the other apps published there under the name `plenty`: apt at `/apt`, dnf at `/rpm` and pacman at `/arch`, signed with the OpenPGP key `B0B95BF2B3E883399AD408210F7B5D50F63E25E8`. The `apt`, `dnf` and `pacman` sections of `native-packages.yaml` configure them: native-packages publishes straight into the R2 bucket `pkgs` behind the site (one folder per repository), under a lock, keeping the newest 5 versions of each package, so a worker whose coordinator lags behind the newest release can still get the coordinator's version. Alpine packages are attached to the release only.

native-packages' reusable workflow publishes them when the repository variable `PUBLISH_HOSTED` is `true`, for a stable release only, with these repository secrets:

- `NATIVE_PACKAGES_GPG_KEY`: the repositories' OpenPGP secret key, ASCII-armoured (`NATIVE_PACKAGES_GPG_PASSPHRASE` too if it has a passphrase).
- `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`: an R2 API token with Object Read & Write on the `pkgs` bucket alone.

The packages depend on Docker and git, each in the name its distribution packages it, so a machine with Docker's own packages keeps them: `docker.io | docker-ce` and `git` for DEB, `(moby-engine or docker-ce or docker)` and `git` for RPM (Fedora's, Docker CE's and openSUSE's Docker), `docker`, buildx and `git` for Arch and Alpine. DEB and RPM recommend buildx (`docker-buildx`, or Docker CE's `docker-buildx-plugin`) and Compose rather than depend on them, as Debian 12 has no `docker-buildx`; apt, dnf and zypper install recommendations by default. The AUR recipe names the Arch package's. Their script after an install or upgrade (`packaging/postinstall.sh`) prints nothing unless someone has to act.

## Release key

A worker that nothing else installed (a Mac without Homebrew, Windows, a copy the installer made) replaces itself with a release's build only when the release's `checksums.txt` carries an Ed25519 signature made with the release key, whose public half each build carries in `internal/selfupdate/update-public-key.hex`. While that file is empty, releases go out unsigned and such workers say they can't update to them; once it names a key, the release workflow signs `checksums.txt` with the secret `TAKT_UPDATE_SIGNING_KEY` (the private key as PKCS#8 PEM) and fails without it. Make the key once as native-packages' guide "Release signatures and attestations" says, commit its public half, and keep the private half in that secret and a backup outside GitHub, never in a repository. Keep it for good: builds trust only the key they carry, so a new key reaches workers only through a build signed with the old one, or a fresh install.

## Prereleases

A tag with a `-` (`v0.1.0-rc.1`, `-alpha.N`, `-beta.N`) runs the same workflow as a prerelease: everything is built, signed and notarized, and the GitHub release is marked a prerelease. Its notes are `docs/releases/0.1.0-rc.1.md` if committed, else those of the release it previews (`0.1.0.md`).

Its Linux packages are DEB, RPM and Arch, built from the same [`native-packages.yaml`](native-packages.yaml), attached to the prerelease and published to the **beta channel** of the repositories at pkgs.plenty.is. The beta channel is a repository of its own in each stable one's `beta/` folder (`apt/beta`, `rpm/beta`, `arch/beta`), named `plenty-beta` and signed by the same key. A prerelease goes there alone; a stable release goes to stable and then to beta, so beta always offers the newest build of either kind. `beta: true` on `apt`, `dnf` and `pacman` turns it on.

Nobody gets a prerelease without asking: the stable repositories, the AUR, the Homebrew tap, the Nix flake and takt.now never see one. A machine reads the beta repository after `curl -fsSL https://takt.now/install | sh -s -- --beta`, and from then on its package manager offers prereleases too, so a packaged worker follows a coordinator that runs one. A prerelease has no Alpine package, AUR recipe or Homebrew formula: native-packages leaves those to stable releases and says so in the build's log. The packages' metadata is in [`packaging/nfpm.yaml`](packaging/nfpm.yaml).

The repositories are shared with Plenty's other apps. Every app that publishes there must use native-packages 0.16.1 or later, or its stable release indexes the beta RPMs into the stable repository.

Delete a test prerelease with `gh release delete v0.1.0-rc.1 --cleanup-tag`. That leaves its packages in the beta repositories.

## The install line

`takt.now/install` ([`install.sh`](install.sh)) installs the `takt` package on Linux from the package repository at `https://pkgs.plenty.is` (`apt/`, `rpm/` for dnf and zypper, `arch/`), signed by the key `B0B95BF2B3E883399AD408210F7B5D50F63E25E8`, which the script pins and checks before trusting a download. On a Mac it runs `brew install crmne/tap/takt`, or installs the release's archive into `/usr/local/bin` without Homebrew. A distribution it has no package manager for gets a refusal that points at the manual steps, never a fallback. The script's prefixes and fingerprint sit together at its top; change them there when the repository moves or its key rotates. `TAKT_PKGS_URL` points it at another repository signed by the same key, for testing. A coordinator serves the same script at `/install.sh`, from its build, and its join line runs it on Linux when the coordinator runs a stable release; a pre-release or development coordinator serves its own build.

To try the packages without publishing anything, run the Packaging workflow by hand with no version: it builds snapshot Linux packages and recipes and keeps them as a workflow artifact.

## Windows signing

Tag releases sign `takt.exe`, `takt-worker.exe` (the windowed build the worker's Scheduled Task runs) and the MSIs with Azure Artifact Signing, as **PlentyLabs UG (haftungsbeschränkt) & Co. KG**, through native-packages: `windows.signing` in `native-packages.yaml` turns it on, `native-packages sign-windows` signs both programs before the zip and the MSI pack them, and `native-packages build` signs each MSI before recording its checksum. Each signature is SHA-256 Authenticode with Microsoft's RFC 3161 timestamp, checked before the job uploads anything. The account is the one Carmine's Windows apps share, managed in `crmne/terraform` (`azure/signing.tf`).

Azure Artifact Signing doesn't run on Arm runners, so the `windows` job runs on x64 and signs and packages both architectures.

No secret is involved. The `windows` job runs in this repository's `windows-signing` environment, which deploys only from `v*` tags, and signs in through GitHub's OIDC token as an Entra app that trusts only that environment and holds the "Artifact Signing Certificate Profile Signer" role on the account. The environment's variables, none of them secret, are `AZURE_CLIENT_ID`, `AZURE_TENANT_ID`, `AZURE_SUBSCRIPTION_ID`, `AZURE_SIGNING_ENDPOINT`, `AZURE_SIGNING_ACCOUNT` and `AZURE_SIGNING_PROFILE`.

Without the signing variables, releases build unsigned; with only some of them, the Windows job fails rather than ship unsigned.

A worker joined with an unsigned build makes `takt-worker.exe` itself, from `takt.exe`; a signed one a release installed stays as it is, since patching `takt.exe` would leave it unsigned.

## Windows Installer package

[`packaging/windows/takt.wxs`](packaging/windows/takt.wxs) (WiX 5) installs `takt.exe` and `takt-worker.exe` for the current user, without administrator rights, in `%LOCALAPPDATA%\takt\bin`, where the install line puts them too, and adds that folder to the user's `PATH`. An update replaces them; uninstalling removes them and the `PATH` entry, never Takt's state or cache. [`packaging/windows/msi.ps1`](packaging/windows/msi.ps1) builds it for native-packages' `msi` targets.

## macOS notarization

`takt` is a command-line program, not an app, so it ships in its archive rather than a DMG: the `macos` job hands each Mac build's directory to `native-packages notarize-macos`, which signs a copy with the Developer ID and submits it to Apple through a ZIP, then archives the signed directory. A bare executable can't carry a stapled ticket; Gatekeeper looks the ticket up online. Configure these repository secrets:

- `APPLE_CERTIFICATE_P12`: base64 PKCS#12 Developer ID Application certificate and private key.
- `APPLE_CERTIFICATE_PASSWORD`: its export password.
- `APPLE_SIGNING_IDENTITY`: the exact `Developer ID Application: Name (TEAMID)` identity.
- `APPLE_ID`, `APPLE_TEAM_ID`, `APPLE_APP_PASSWORD`: the Apple account's email, Team ID and an app-specific password.

A complete set signs and notarizes; none ships the builds unsigned; an incomplete set fails.

## One-time setup

- The GitHub repository `crmne/takt`, with a `windows-signing` environment limited to `v*` tags and the six variables above.
- An Entra app trusting `crmne/takt`'s `windows-signing` environment, with the Signer role on the signing account: add it to `crmne/terraform` (`azure/signing.tf`) as Spotifast's is.
- The Apple secrets above on the repository.
- For the recipes: `AUR_SSH_KEY`, `AUR_KNOWN_HOSTS` and `HOMEBREW_TAP_SSH_KEY` secrets (`packaging.yml`).
- For the package repositories: the `NATIVE_PACKAGES_GPG_KEY`, `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` secrets, then the variable `PUBLISH_HOSTED` set to `true`.
- For the release key: its public half in `internal/selfupdate/update-public-key.hex` and the secret `TAKT_UPDATE_SIGNING_KEY`.

## Nix flake

[`flake.nix`](flake.nix) packages the release's own build ([`nix/package.nix`](nix/package.nix)): the archive from the GitHub release, checked against the checksum in [`nix/release.json`](nix/release.json). That file is the only part that changes with a release. native-packages writes it from [`packaging/nix/release.json.in`](packaging/nix/release.json.in) and `packaging.yml`'s `nix` job commits it to `main` after a stable release, while the variable `PUBLISH_NIX` is `true`; a prerelease never changes it. So the flake on `main` installs the latest release, and the flake at a release's tag still names the release before it. A Takt in the Nix store never replaces itself: the worker says so in `takt status`, with `nix flake update takt` as the fix. The flake also offers a devshell (`nix develop`) with Go and the tools `script/check` uses.

The flake also exports a NixOS module ([`nix/nixos.nix`](nix/nixos.nix)) and a nix-darwin module ([`nix/darwin.nix`](nix/darwin.nix)). `services.takt.coordinator.enable` and `services.takt.worker.enable` turn each service on separately. On NixOS they run as system services under a `takt` account, as `takt setup` sets them up, and `services.takt.settings` is written to `/etc/takt/system.json`:

```nix
services.takt = {
  enable = true;
  settings.users = ["alice"];
  coordinator.enable = true;
  coordinator.openFirewall = true;
};
```

The NixOS coordinator links `takt-builds` (`services.takt.coordinator.builds`), the release's builds for Linux, macOS and Windows, into its builds folder. It serves them to joining machines and to a Mac's Linux VM without fetching them from GitHub. The folder is then the `takt` account's alone, not its group's, so `script/deploy-local` can't put builds there; set `services.takt.coordinator.builds = null` to deploy them by hand instead. The next activation then makes the folder writable by the group again; the deploy and the coordinator's downloads replace the links left in it.

On a Mac they run as LaunchAgents of `system.primaryUser`, as a per-user install does, since nix-darwin installs user agents for that user only:

```nix
system.primaryUser = "alice";
services.takt = {
  enable = true;
  worker.enable = true;
};
```

`services.takt.wholeMachine.enable` installs it for the whole Mac instead, as `takt setup --whole-machine` does: a hidden `takt` account, `/etc/takt/system.json`, and LaunchDaemons with takt's own labels (`now.takt.worker`, `now.takt.coordinator`) that start at boot with nobody logged in. macOS VMs need a login session, so such a Mac runs Linux container jobs only. Its worker joins as root, like the NixOS one. `uid` has no default, because macOS's hidden accounts use ids in the same range and differ by release. Pick one that is free as both a user and a group id (`dscl . -list /Users UniqueID`, `dscl . -list /Groups PrimaryGroupID`):

```nix
system.primaryUser = "alice";
services.takt = {
  enable = true;
  wholeMachine = {
    enable = true;
    uid = 394;
  };
  worker.enable = true;
};
```

`wholeMachine` starts with empty state in `/var/db/takt/state`. It does not move a per-user coordinator's fleet; to keep one, run takt's own installer (`sudo takt setup --whole-machine`), which moves it, before switching to the module. The installer picks the `takt` account's id itself, and nix-darwin skips an account whose id differs from the configured one, leaving its group members unchanged. So on a Mac the installer set up, set `uid` to what `id -u takt` prints (`id -g takt` prints the same number).

On either, `services.takt.devcontainer` writes `/etc/takt/devcontainer.json`, the image for projects without one, and `services.takt.hookWrappers` writes `/etc/takt/hook-wrappers`, the wrappers the agents' hook looks through.

A Nix-managed worker joins once by hand. `takt join-command` prints a line for a machine with takt installed already, `takt worker join --url 'URL' --urls 'URLS' --pin 'PIN' --token TOKEN`; it takes its values from there. A line from `takt join-command --replace NAME` ends with `--name NAME`; pass that too, because its token joins only under that name. As root, for a whole-machine install, the line reads `--token-file FILE --no-agents` in place of `--token`: a command line's token can land in sudo's log, and the coding agents belong to the person, whose own shell runs `takt skill install` after the join to teach the agents to use Takt, and `takt herdr setup` to install the launchers that give each agent its own scratch folder and protection; a Nix update leaves a launcher naming the Takt it was installed from, so run `takt herdr setup` again after each update; when `takt skill status` shows Takt's MCP server outdated or broken, point its command at the Takt the update installed, in the file the status names, which keeps any environment settings you added; open a new interactive shell and run `takt doctor` to confirm the install, and `takt sessions` shows a started agent protected once you start one. The per-user line's `--token` shows in the process list while the join runs, an accepted tradeoff, since the token is that person's own and the installer line prints it just as plainly. On a shared host, run the same join with `--token-file FILE`. A coordinator on an older Takt prints no installed line at all: update it, or join with the installer line it prints instead. That installer refuses on NixOS, where the join is by hand: take the pin and token from its line and run `sudo takt worker join --url 'URL' --pin 'PIN' --token-file FILE --no-agents`, adding `--urls 'URLS'` only when that line supplies it. The URL in that installer line ends in `/install`: give `--url` the same address without the suffix, since the worker appends `/worker/connect` itself. On a `wholeMachine` Mac the installer installs for one person, and that join refuses because Takt runs for the whole machine there already: update the coordinator, or run the root join of the macOS `wholeMachine` bullet below with the pin and token from the installer line, without `--urls 'URLS'` when the coordinator prints none, as an older Takt does. Put the token in a file only you can read, so it never shows in a process list. The join tries to remove the file but goes on if it cannot, so keep the file in a folder the joining user can write, and delete it yourself if it is still there afterward:

- NixOS, as root, since the marker makes this a whole-machine install: `sudo takt worker join --url 'URL' --urls 'URLS' --pin 'PIN' --token-file FILE --no-agents`, or without `--urls 'URLS'` when the coordinator prints none, as an older Takt does. The worker service runs as `takt`. Before each start it runs `takt system finish-leaving`, the part of `takt system repair` that takes the coordinator's tunnel key out after a removal; the module declares the rest (the sudo rule for `--here` jobs, `takt.slice`, and `takt-containers.slice` with its polkit rule for Interactive mode).
- macOS with `wholeMachine`, as root: `sudo takt worker join --url 'URL' --urls 'URLS' --pin 'PIN' --token-file FILE --no-agents`, or without `--urls 'URLS'` when the coordinator prints none, as an older Takt does. The join bootstraps the module's `now.takt.worker` daemon.
- macOS per user, as `system.primaryUser`: `takt worker join --url 'URL' --urls 'URLS' --pin 'PIN' --token-file FILE`. The module sets `TAKT_EXTERNAL_SERVICE` to its agent's label, so the join installs no LaunchAgent of its own and restarts that agent, which also picks up a rejoin. Run it in a shell started after activation, which has that variable; in an older shell the join installs a second agent. The agent runs while the credential exists. On a Mac that already has a per-user install, retire its worker agent before activating the module, so one agent supervises the worker: `launchctl bootout gui/$(id -u)/now.takt.worker` and `rm ~/Library/LaunchAgents/now.takt.worker.plist`. Do the same for `now.takt.coordinator` only when the module runs the coordinator too; its database in `~/Library` stays, and the module's agent uses it. Do not run `takt uninstall` for this: it deletes Takt's state, the coordinator's database included.

To drop a person from `settings.users` (`wholeMachine.users` on macOS), first remove the worker from the fleet (`takt remove NAME`) and check that the coordinator's tunnel key is gone from their `~/.ssh/authorized_keys`: cleanup searches only the people listed at that time. A join also gave each listed person read access to the worker's credential (`<state>/worker.json`) by ACL; remove theirs with `sudo setfacl -x u:NAME <state>/worker.json` on Linux, or `sudo chmod -a "user:NAME allow read" <state>/worker.json` on macOS (`/bin/chmod`, not GNU chmod). Removing the worker revoked the old credential, so a copy they took no longer works. The join also let each listed person write the builds folder (`/var/lib/takt/builds` on Linux, `/var/db/takt/builds` on macOS) and, where Takt keeps its own programs, `/usr/local/lib/takt`, by ACLs that new files inherit. Take theirs away on each folder: `sudo setfacl -R -x u:NAME DIR` and `sudo setfacl -R -x d:u:NAME DIR` on Linux. On macOS, `sudo chmod -R -N DIR` clears every person's entries at once; the people still listed keep their access through the `takt` group, and the next join grants their entries again.
