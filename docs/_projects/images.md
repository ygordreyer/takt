---
layout: default
title: Project images
nav_order: 1
description: Each project needs an image, a devcontainer or a Dockerfile, so its jobs can run on any of your machines.
---

# Project images

Each project needs an image: a `.devcontainer/` or a `Dockerfile` with its build and test tools. Takt runs the project's Linux jobs in it, on any of your machines.

You don't have to write it. Each agent session starts knowing whether the project has one, and the agent adds one when it's missing: Takt's skill tells it how.

## Without one

Portable Git jobs without an image, and without a machine default (below), require a Linux worker offering an offline [MXC sandbox](/safety/#execution-choices). A machine default replaces that sandbox with a container that has network access, and `takt run` says so. If none is available, Takt stops and explains what is missing.

To fix it, ask your agent: "Give this project a devcontainer for Takt." Or write `.devcontainer/devcontainer.json` and `.devcontainer/Dockerfile` yourself, with the tools the project's build and tests use, for amd64 and arm64. Tools only tests need, such as a browser, belong there rather than in a production image.

## Which image Takt uses

| Takt looks for | Notes |
| :--- | :--- |
| `image` in [`takt.yml`](/takt-yml/) | An image name, a Dockerfile path, or `.devcontainer`. |
| `.devcontainer/devcontainer.json` or `.devcontainer.json` | Also `.devcontainer/<name>/devcontainer.json` when there is exactly one. Its compose services start beside the job. |
| A `Dockerfile` at the repository's root | |
| Your `takt/devcontainer.json`, then `/etc/takt/devcontainer.json` | The machine's default, for projects with none of the above. Yours is in `$XDG_CONFIG_HOME/takt/` on Linux (`~/.config/takt/` when it is unset), `~/Library/Application Support/takt/` on a Mac and `%AppData%\takt\` on Windows, which has no `/etc` default. It must name an `image`: a build context outside the project never ships with the job. |

One machine builds the image and pushes it to the coordinator. The others pull it from there. `takt run` says in one line, on stderr, when the image is ready.

When a lockfile or the Dockerfile changes, the machine that builds the new image takes the steps that didn't change from the last image of that Dockerfile and target in the coordinator's registry, so it runs only the steps from the first change on, even when its own build cache is empty. Docker reads the step cache from the image itself (`--cache-to type=inline`), so only the final stage's steps are reused in a multi-stage build. Build secrets aren't in the image or its cache.

Package and build caches (cargo, Gradle, npm, Go and others) persist per project on each machine. A Rust project's jobs that run at once each get a cargo target dir of their own, so they neither wait for cargo's lock nor overwrite each other's crates.

## Secrets in the build

To install private packages, an image build needs a token. Declare it in [`takt.yml`](/takt-yml/) as a secret:

```yaml
secrets:
  NPM_TOKEN: $(pass show npm/token)
build_secrets: [NPM_TOKEN]
```

Then mount it in the Dockerfile step that needs it:

```dockerfile
# syntax=docker/dockerfile:1
...
RUN --mount=type=secret,id=NPM_TOKEN,env=NPM_TOKEN npm ci
```

Only names listed in `build_secrets` are available to the build. Omit it to keep secrets for runtime only. The mount disappears after that step. Trust the Dockerfile and avoid logging or copying a value into the image. Rotating a value does not invalidate cached build steps.

A devcontainer's compose file can give a secret another id:

```yaml
services:
  app:
    build:
      secrets: [npm]
secrets:
  npm:
    environment: NPM_TOKEN   # the secret's name in takt.yml
```

## macOS and Windows jobs

Automatic macOS and Windows jobs ship a checkout to an offline MXC sandbox or a configured VM. Windows setup in `takt.yml` requires a project VM. See [Run Windows and macOS jobs](/windows-and-macos/).
