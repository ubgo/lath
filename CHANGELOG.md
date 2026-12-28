# Changelog

All notable changes to this project are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Each module is versioned independently, because they are independently importable: `kit`, `pipeline`, `steps` and `cmd/lath` can move at different speeds. A tag names the module it belongs to (`kit/v0.2.0`), except the runner, which tags bare.

## [Unreleased]

### Added

- **Flows (experimental).** A target may be a flow: an exported `func(workflow.Ctx, In) (Out, error)`, or an exported variable made with `workflow.Define`, on `github.com/ubgo/workflow` v0.3. `lath run <flow>` rehearses it and changes nothing; `--apply` runs it and keeps every finished call in `.lath/runs/`. New commands `lath runs`, `lath resume <run>` (with `--from=<call>` and `--dry-run`), `lath send <run> <signal> <value>` (with `--no-resume`) and `lath undo <run>` (with `--skip=<call>`, and `--older` for a run that is not the newest of its flow); `lath tui <flow>` stops before each call. See `docs/FLOWS.md`.
- **`action`**, a new module: the `Action` type, a typed job with an optional dry run, undo and idempotency key, that never imports the workflow library.
- **`actions`**, a new module: `git.ResolveCommit`, `docker.Build`, `Push`, `RunOnce`, `Start`, `WaitHealthy`, `StopPrevious` and `caddy.Route`.
- **`flowrun`**, a new module: runs a definition's flows; imported only by the dispatcher lath generates.
- `task check:contract` checks the three new modules against a local workflow checkout until they and workflow v0.3.0 are tagged.

### Changed

- `runs` is no longer a possible namespace: `.lath/runs/` holds run history, which lath neither discovers targets in nor hashes. Go files left there are named in a warning. `docker.Start` refuses the release `latest`.

## [kit/v0.1.5] — 2026-12-06

For a deploy driven through a build host: lath runs on one machine, the images are built on another, and the deploy's last hop must use a key that lives only in a password manager on the build host.

### Added

- `kit/sshagent` — a private ssh-agent for one job, on whichever machine a `Runner` points at. `AddFrom` runs a command there (a password manager's show) and pipes its output into `ssh-add` there, keeping only the armoured key block, so a key that lives on a build host goes into an agent on that host without being written to a file or crossing the connection to the machine running lath. `Host` returns an `ssh.Host` that offers that agent's keys and no others (`-F none`, `IdentityAgent`, `IdentityFile=none`); `KeyLifetime` is the backstop for a run that never reaches `Stop`. For a deploy whose target accepts only a restricted key held in a password manager on the build host.
- `kit/lock.AcquireOn` — an `flock(1)` held on the machine a `Runner` points at, for as long as this process keeps it: one command that takes the lock and waits on its stdin, so a killed process or a dropped ssh connection releases it. Refusals name the holder; `Release` reports a hold that ended early. For one deploy at a time on a build host that several machines drive.
- `kit/ssh.Host.Args` — ssh's flags and target without the command, for running ssh through another machine's `Runner` (a build host reaching a deploy target) with the same `BatchMode` and connect-timeout defaults `Run` uses.

## [kit/v0.1.2] · [steps/v0.1.1] — 2026-11-10

### Added

- `kit/golang` — compiles Go binaries on the host for an image to copy, so the machine's build cache carries over instead of every image build starting cold. One `go build` for every main package, `CGO_ENABLED=0`, `-trimpath -buildvcs=false`, `-X` stamps, and `GOTOOLCHAIN` pinned to the toolchain the workspace or module names (`ReadToolchain`), so a newer local Go never builds a different binary than CI. The output folder is cleared first and every expected binary is proven present afterwards.
- `steps/golang.Build` — the pipeline step over it (`build-binaries`). `VarsFromState` binds `-X` stamps to state the way `docker.Build.ArgsFromState` binds build args; `BuildTimeVar` stamps the build time. The example definition uses it.
- `steps/docker.CheckImage` — refuses the image in `KeyImage` unless it is for the expected platform and carries the expected labels, for an image built in one job and shipped from another, where the tag alone cannot prove it is the right one.
- `common.KeyRevision` — the full commit SHA, provided by `git.ResolveCommit` beside `KeyCommit`.
- `steps/docker.Build` labels every image with `org.opencontainers.image.revision` (the full commit, from `KeyRevision`). `OmitRevision` turns it off.
- `kit/docker` — `BuildOptions.NoProvenance` (`--provenance=false`: one manifest instead of an index with an attestation, which survives `docker save` / `docker load` whole), `Client.InspectImage` and `ImageInfo`, and the `LabelRevision` / `LabelSource` OCI label keys.
- `kit/git` — `Client.Revision`, the full SHA of HEAD.
- `kit/argv` — splits a target's arguments into positionals and flags and refuses a flag it does not know, suggesting the closest one, so `--prebuit` is an error instead of silently ignored.

### Changed

- `steps/docker.Build` now requires `KeyRevision` unless `OmitRevision` is set. A pipeline that produces `KeyCommit` with its own step rather than `git.ResolveCommit` fails `Validate` until it provides `KeyRevision` too or sets `OmitRevision`. A revision label in `Options.Labels` needs `OmitRevision`.
- `git.ResolveCommit` refuses to continue if HEAD moved between reading the short and the full commit, which would tag and label the image with different commits.

- `task lint` runs `golangci-lint` (default linters, `.golangci.yml`) on every module and is part of `task check`.

- Licensed under Apache-2.0 (was MIT), matching the rest of the ubgo libraries.

### Upgrading to steps/v0.1.1

Every one of these fails loudly (a validation error or a failing test), none silently:

- **A pipeline that sets `KeyCommit` with its own step** (not `git.ResolveCommit`) and uses `docker.Build`: provide `KeyRevision` too, or set `OmitRevision`.
- **A revision label already in `docker.Build`'s `Options.Labels`:** delete it (Build now adds it from `KeyRevision`), or set `OmitRevision` to keep yours.
- **Tests that fake git with `runner.Fake`:** `ResolveCommit` now also runs `git rev-parse HEAD`. Script a reply whose output starts with the short commit, or the step reports `ErrNoCommits` or that HEAD moved.
- **Tests that assert `docker.Build`'s exact command line:** it now carries `--label org.opencontainers.image.revision=<full commit>`.

### Fixed

- `kit/lock` — the lock file is published with its contents in one step, so a racing `Acquire` never sees it empty.
- `kit/lock` — the Windows build no longer spawns `ps`. It is usually present there (Git for Windows ships MSYS's) yet cannot report a Windows process's start time, so every `Acquire` paid for up to three useless spawns capped at two seconds each, and a fail-fast refusal took 1.9s on CI. `processStart` and `isZombie` are unix-only; Windows returns the documented "unverifiable" answers without running anything.

## [kit/v0.1.1] — 2026-09-19

### Fixed

- `kit/remotefs` — a write lands in a temporary beside the target and is renamed over it, never redirected into it. Redirecting opened the existing file for writing, so a deploy user could not replace a root-owned 0644 file in a directory it owned, and a production deploy stopped at `ensure-route` with `Permission denied` while trying to write a file whose bytes had not changed. Renaming needs only the directory and is atomic. A directory at the target path is refused rather than moved into.
- `kit/caddy.EnsureSite` — skips the write when the file on disk is already byte-identical, and on a failed validation restores the previous file rather than deleting it, so a rejected replacement no longer takes a working route down.

## [kit/v0.1.0] · [pipeline/v0.1.0] · [steps/v0.1.0] · [cmd/lath/v0.1.1] — 2026-09-06

The first tagged release of every module, so a definition resolves them from the module proxy rather than through `replace` directives pointing at one machine's checkout.

### Added

- `kit/github` — GitHub releases and their artifacts, over the REST API rather than the `gh` CLI, with the assets readable back so a publish can verify itself.
- `kit/brew` — renders a Homebrew formula for a released binary. Rendering only; which tap, and what the description says, stay with the caller.
- `kit/checksum` — the `checksums.txt` manifest, in the format `sha256sum -c` reads.
- `kit/git` — the write half: `Clone`, `Commit`, `Push`, `Tag`, `PushTag`, `WithIdentity`. The package was read-only while a deploy was its only caller; publishing needs writes, and the alternative was project code shelling out to git.
- `kit/docker` — `Images`, `RemoveImage`, `Reference`, `TagOf`.
- `steps/docker.UseImage` — deploy an image that already exists, so a rollback ships the artifact that was running rather than a rebuild of it.
- `task cover` — per-package coverage and a statement-weighted total across every module, with a README badge and a CI floor.
- `task sigverify` — proves every function signature in the reference docs matches the one that exists.

### Changed

- `docker.Migrate` is now `docker.RunOnce`, and `common.SwitchTraffic` is now `common.Request`. Both were named for a *use* rather than for the mechanism; see [CLAUDE.md](CLAUDE.md).
