# Flows

A flow is a deploy written as plain Go on top of `github.com/ubgo/workflow`. Every call to an action is saved as it finishes, so a run that fails or is killed carries on where it stopped instead of starting again. Flows sit next to pipelines: a definition can have both, and `pipeline` and `steps` are unchanged.

> **Status: experimental.** `action`, `actions` and `flowrun` are new modules. They have no tag yet, and `flowrun` needs `github.com/ubgo/workflow` v0.3.0, which is not tagged either. Until then they are built against local checkouts (see [Working on it](#working-on-it)).

## A deploy

```go
package main

import (
	"time"

	"github.com/ubgo/lath/actions/caddy"
	"github.com/ubgo/lath/actions/docker"
	"github.com/ubgo/lath/actions/git"
	_ "github.com/ubgo/lath/flowrun" // lath runs the flows through it
	"github.com/ubgo/workflow"
)

type DeployInput struct {
	Env  string `json:"env"`
	Repo string `json:"repo"`
	App  string `json:"app"`
	Site string `json:"site"`
}

type Release struct {
	Image  docker.Image `json:"image"`
	Commit string       `json:"commit"`
}

// Deploy builds, pushes, starts, checks, routes and retires.
func Deploy(ctx workflow.Ctx, in DeployInput) (Release, error) {
	commit, err := workflow.Do(ctx, "commit", git.ResolveCommit, git.Here)
	if err != nil {
		return Release{}, err
	}
	built, err := workflow.Do(ctx, "build", docker.Build, docker.BuildInput{Repository: in.Repo, Tag: commit.Short, Context: "."})
	if err != nil {
		return Release{}, err
	}
	image := built.Image
	if _, err := workflow.Do(ctx, "push", docker.Push, docker.PushInput{Image: image}, workflow.Retry(workflow.RetryPolicy{Attempts: 3})); err != nil {
		return Release{}, err
	}
	app, err := workflow.Do(ctx, "start", docker.Start, docker.StartInput{Image: image, Name: in.App, Network: "web", Port: 8080})
	if err != nil {
		return Release{}, err
	}
	if _, err := workflow.Do(ctx, "healthy", docker.WaitHealthy, docker.HealthInput{App: app, Timeout: 2 * time.Minute}); err != nil {
		return Release{}, err // the old release is still serving
	}
	if _, err := workflow.Do(ctx, "traffic", caddy.Route, caddy.RouteInput{Site: in.Site, Upstream: app.Addr, Container: "caddy", SitesDir: "/srv/sites"}); err != nil {
		return Release{}, err
	}
	_, err = workflow.Do(ctx, "stop-old", docker.StopPrevious, docker.StopInput{Keep: app})
	return Release{Image: image, Commit: commit.SHA}, err
}
```

lath finds a flow the same way it finds any target: an exported function, here with the shape `func(workflow.Ctx, In) (Out, error)`. A flow that needs options, such as the signals it accepts, is an exported variable instead:

```go
var Release = workflow.Define("release", release, workflow.Accepts(approve))
```

The definition's `go.mod` must require `github.com/ubgo/lath/flowrun`, and one of its files must import it (the blank import above). Only lath's generated code uses it, so without that import `go mod tidy` would drop it. lath says so, with the command to run, if it is missing.

## Commands

```sh
lath run deploy prod --repo=registry.example.com/shop --app=shop --site=shop.example.com
                                        # a rehearsal: every docker and caddy command it would run, nothing changed
lath run deploy prod --repo=registry.example.com/shop --app=shop --site=shop.example.com --apply
                                        # does it; every call is kept in .lath/runs/
lath runs                               # the saved runs and how each ended
lath resume <run>                       # carry on: calls that finished are not done again
lath resume <run> --from=build#0        # build again, and everything after it
lath resume <run> --dry-run             # which calls would run again, and which are kept
lath send <run> approve true            # answer a run that waits, then carry on
lath undo <run>                         # undo what it made, newest first
lath tui deploy prod --apply            # stop before each call: enter runs it, c runs the rest, q stops
```

Input comes from the words after the flow's name: positional words fill the simple fields in order, `--field=value` sets one by its JSON name, and `--input=<json>` gives the whole value. `--apply` and `--run` belong to lath, so a field named `apply` or `run` is set through `--input` or by position. `--run=<id>` names a new run instead of the generated id; an id already saved is refused, and `lath resume <id>` carries that run on.

Exit codes: 0 done, 1 lath itself could not run (the store, a lock), 2 a usage mistake, 4 the run failed or was cancelled (for `lath undo`: an undo failed, or it was refused because a call has no undo; the message says which; a run that has not stopped, or one with later runs and no `--older`, is a usage refusal, 2), 5 the run waits for something (`lath send` or `lath resume` continues it), 130 you stopped it (`q` in the tui or at a signal prompt, or Ctrl-C; `lath resume` continues a real run). One limit of `q`: the call it stopped before counts as cut off, so if it is `docker.Start` or `caddy.Route`, a later `lath undo` of that run asks you to check it and name it with `--skip`.

### A rehearsal changes nothing

Without `--apply` each action runs its dry run, which says what it would do and returns a stand-in result, so the rest of the flow can be rehearsed. Actions that only read (`git.ResolveCommit`) run for real, so the rehearsal names the image it would build. Nothing is written, not even history. `lath plan` and `lath dry-run` on a flow are rehearsals too: they run the read-only actions and the dry runs (which may look at the machine, such as listing containers), and print text (`--json` is not read for flows).

### Runs are kept in `.lath/runs/`

One folder per run, private to your user, with a `.gitignore` so it is never committed. lath ignores the folder when it looks for targets and when it decides whether to compile again. A second `--apply` of the same flow while one runs is refused.

### Resume

- A run that was killed, or that waits, carries on as it stands.
- A failed run starts again from the call that failed. `--from=<call>` starts it from an earlier one; `--dry-run` shows what that would do again before you do it.
- A run that ended is left alone unless you name `--from`.

### Undo

`lath undo <run>` undoes the run's calls newest first, each by a run of its own (`<run>/undo-<hash>`), so an undo that is killed halfway carries on without undoing anything twice when you run `lath undo` again, with the same or another `--skip` list; `lath resume` of an undo run says so. It knows the undo of lath's own actions: `docker.Build` removes the image when this run created the tag (a tag that was there before, or one another deploy's container uses, is kept; after `lath resume --from` at or before the build, the build finds its own tag and the undo keeps it and says so), `docker.Start` stops and removes the container when this run created it (one it found already running is left), `caddy.Route` puts the old site file back (or removes it) while the file still holds what this run wrote (one changed since is left, and the undo stops), and `docker.WaitHealthy` has nothing to undo. A call a crash cut off may have made something its record does not show, so undo refuses it unless its action is keyed (`WithKey`: running it again makes the same one thing): `docker.Build` (the tag names the image) and `docker.WaitHealthy` (makes nothing) are; `docker.Start` and `caddy.Route` are not, so after a crash during one of them (even once `lath resume` finished the run), look at the container or site file, clean up by hand, and name the call with `--skip`. Undo of a run that is not the newest run of its flow is refused, listing the later runs: a later deploy may serve from the container or site file the older run made. Undo the later runs first, or check by hand, then pass `--older`. `lath resume` and `lath send` refuse an older run the same way, since carrying it on could route traffic back to it and stop what the later run deployed; `--older` lets them. While `LATH_MODE` asks for a rehearsal (`lath plan`, `lath dry-run`), `resume` runs only with `--dry-run`, and `send` and `undo` are refused. A run whose flow was since renamed, removed or given another input can still be undone from its saved calls; lath then takes only the runs folder's lock (not a `Target` machine's lock) and says so. Your own actions' undos are listed by an optional function in the definition's root:

```go
func UndoActions() []undo.Action { ... }
```

It refuses, and undoes nothing, when:

- a call made something it cannot undo: `docker.Push`, `docker.RunOnce` and `docker.StopPrevious` have no undo, and a call that failed may or may not have happened. Undo those by hand, then name them: `lath undo <run> --skip=push#0,migrate#0`.
- the run has not stopped: it may still change things. Finish it first (`lath resume`, or `lath send` for a run that waits).
- two undo actions have the same name, including one that lath already has.

Skipping a call does not undo it. Undoing a finished deploy with `--skip=stop-old#0` puts the old site file back while the old containers it pointed at are already gone, then removes the new container: the site goes down. Bring the old release back first (deploy it again), or undo only a deploy that failed before `stop-old`.

## Actions

An action is a typed job: `action.New(name, run)`, with an optional `WithDryRun`, `WithUndo` and `WithKey`, or `action.Read(name, run)` for one that only reads. Actions take a plain `context.Context` and never import `workflow`, so they can be used outside a flow and tested on their own.

| Action | What it does | Dry run | Undo |
|---|---|---|---|
| `git.ResolveCommit` | the commit of a checkout; refuses uncommitted changes unless `AllowDirty` | runs (it only reads) | none needed |
| `docker.Build` | builds an image tagged by commit | prints the command | removes the image if this run created the tag and no other deploy's container uses it |
| `docker.Push` | pushes it | prints | none |
| `docker.RunOnce` | runs a command in the image once (`--rm`) | prints | none |
| `docker.Start` | starts `<name>-<release>` (a release has no `-` in it), again only if it is not running; refuses a container of that name lath did not start for this app from this image | prints | stops and removes it, if this run created it |
| `docker.WaitHealthy` | waits for its HEALTHCHECK, an uptime, or a URL | prints | nothing to undo |
| `caddy.Route` | writes a site file, validates and reloads caddy | prints the file | restores or removes it, unless it changed since |
| `docker.StopPrevious` | stops and removes every older `<name>-<release>`; another app's `<name>-worker-*` is left alone | lists them | none |

Each action runs where its input says: an `On ssh.Host` field, or for `WaitHealthy` and `StopPrevious` the host of the app they are given. An empty host is this machine. Published ports bind to 127.0.0.1 only.

## Working on it

Until `action`, `actions`, `flowrun` and workflow v0.3.0 are tagged, these modules are not in the repository's `go.work`, because a module-path pattern reads the `go.mod` of every required version and one that does not exist breaks every command. Check them against a local workflow checkout with:

```sh
WORKFLOW_DIR=../workflow task check:contract
```

It writes its own `go.work` in a temporary folder, so no local path is ever committed.
