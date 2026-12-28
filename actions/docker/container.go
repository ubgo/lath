package docker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ubgo/lath/action"
	dockerkit "github.com/ubgo/lath/kit/docker"
	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/runner"
	"github.com/ubgo/lath/kit/ssh"
	"github.com/ubgo/lath/kit/wait"

	"github.com/ubgo/lath/actions/internal/where"
)

// Defaults for WaitHealthy.
const (
	// DefaultHealthTimeout is how long a container gets to start working.
	DefaultHealthTimeout = 60 * time.Second
	// DefaultSettle is how long a container with no HEALTHCHECK must stay up
	// to count as working. A container that crashes on boot is "running" for
	// an instant, so "is it running" alone calls a crash loop healthy.
	DefaultSettle = 5 * time.Second
)

// nameSeparator joins a release's container name: <Name>-<Release>.
const nameSeparator = "-"

// AppLabel is the label Start puts on every container it starts, with the
// app's Name as its value. StopPrevious retires only containers carrying it,
// so a container started another way (shop-redis beside app shop) is never
// touched, whatever its name.
const AppLabel = "lath.app"

// App is a started release: the container that runs it.
type App struct {
	// Container is the container's name, <Name>-<Release>.
	Container string `json:"container"`
	// Addr is where a proxy on the same docker network reaches it,
	// <Container>:<Port>; empty when no Port was given.
	Addr string `json:"addr,omitempty"`
	// Prefix is what every release of this app's container names start
	// with, so StopPrevious can find the old ones.
	Prefix string `json:"prefix"`
	// On is the machine it runs on.
	On ssh.Host `json:"on,omitzero"`
	// Created is true when this Start ran the container, false when it found
	// it already running (a redeploy of the same release, or a retry after a
	// crash). Start's undo removes only a container it created, so undoing a
	// redeploy never takes down the release an earlier deploy started.
	Created bool `json:"created,omitempty"`
}

// StartInput describes one release's container.
type StartInput struct {
	// Name is the app; every release's container is named <Name>-<Release>.
	// Required, and it should be specific to this app: StopPrevious retires
	// every other container named <Name>-<release> that Start started for
	// this Name (it carries AppLabel).
	Name string `json:"name"`
	// Release tells this release apart, normally the commit the image was
	// built from. Empty takes the image's tag, which Build sets to the commit.
	Release string `json:"release,omitempty"`
	// Image is what to run.
	Image Image `json:"image"`
	// Cmd overrides the image's command.
	Cmd []string `json:"cmd,omitempty"`
	// Network is the docker network to join; Aliases are stable DNS names on
	// it (they need a user-defined network).
	Network string   `json:"network,omitempty"`
	Aliases []string `json:"aliases,omitempty"`
	// Port, when set, is published on 127.0.0.1 only, never on every
	// interface.
	Port int `json:"port,omitempty"`
	// EnvFile is a path ON THE MACHINE the container runs on. Secrets go
	// here, never in Env.
	EnvFile string `json:"env_file,omitempty"`
	// Env are plain settings. They are saved in the run's history and shown
	// by a dry run.
	Env map[string]string `json:"env,omitempty"`
	// Labels are --label values.
	Labels map[string]string `json:"labels,omitempty"`
	// StopTimeout is recorded on the container, so any docker stop honours it.
	StopTimeout time.Duration `json:"stop_timeout,omitempty"`
	// On is where the container runs; the zero Host is this machine.
	On ssh.Host `json:"on,omitzero"`
}

// release is Release, or the image's tag.
func (in StartInput) release() string {
	if in.Release != "" {
		return in.Release
	}
	return dockerkit.TagOf(string(in.Image))
}

func (in StartInput) check() error {
	switch {
	case in.Name == "":
		return fmt.Errorf("docker.start: Name is required")
	case in.release() == "":
		return fmt.Errorf("docker.start: Release (or a tagged Image) is required, so each release gets its own container")
	case in.Image == "":
		return fmt.Errorf("docker.start: Image is required")
	case in.Labels[AppLabel] != "":
		return fmt.Errorf("docker.start: the %s label is set by Start itself; remove it from Labels", AppLabel)
	case in.release() == "latest":
		// A moving tag names no one release: the next deploy of a new
		// latest would find app-latest running the same image name and
		// keep the old container.
		return fmt.Errorf("docker.start: release \"latest\" names no one release; tag the image by commit or set Release")
	case strings.Contains(in.release(), nameSeparator):
		// StopPrevious tells this app's releases from another app's that
		// starts with the same name (api and api-worker) by the release
		// having no separator in it.
		return fmt.Errorf("docker.start: release %q must not contain %q, so app %s's containers are never taken for another app's", in.release(), nameSeparator, in.Name)
	}
	return nil
}

func (in StartInput) app() App {
	a := App{Container: in.Name + nameSeparator + in.release(), Prefix: in.Name + nameSeparator, On: in.On}
	if in.Port != 0 {
		a.Addr = a.Container + ":" + strconv.Itoa(in.Port)
	}
	return a
}

// labels are Labels plus AppLabel.
func (in StartInput) labels() map[string]string {
	out := make(map[string]string, len(in.Labels)+1)
	for k, v := range in.Labels {
		out[k] = v
	}
	out[AppLabel] = in.Name
	return out
}

func (in StartInput) options() dockerkit.RunOptions {
	return dockerkit.RunOptions{
		Name:           in.app().Container,
		Image:          string(in.Image),
		Cmd:            in.Cmd,
		Network:        in.Network,
		NetworkAliases: in.Aliases,
		Port:           in.Port,
		EnvFile:        in.EnvFile,
		Env:            in.Env,
		Labels:         in.labels(),
		StopTimeout:    in.StopTimeout,
		Detach:         true,
	}
}

// Start starts a release's container, next to the previous release's, which
// keeps serving until StopPrevious retires it.
//
// Safe to run again: a container of this name that is running is taken as
// it is (the name holds the release; its settings are kept, and Start says
// so), and one that exists but is stopped is removed and started afresh. Its
// undo stops and removes the container only when this Start created it (see
// App.Created); one already gone counts as removed.
var Start = action.New("docker.start", func(ctx context.Context, in StartInput) (App, error) {
	return start(ctx, where.On(in.On), in)
}).WithDryRun(func(ctx context.Context, in StartInput) (App, error) {
	if err := in.check(); err != nil {
		return App{}, err
	}
	action.Logf(ctx, "would run %s: %s", where.On(in.On).Describe(),
		proc.CommandLine(dockerkit.Program, in.options().RunArgs()...))
	return in.app(), nil
}).WithUndo(func(ctx context.Context, in StartInput, out App) error {
	return undoStart(ctx, where.On(in.On), in, out)
})

func undoStart(ctx context.Context, r runner.Runner, in StartInput, out App) error {
	if !out.Created {
		action.Logf(ctx, "leaving %s running: it was already running when Start looked (a redeploy of this release, or a retry after a crash); remove it by hand if this deploy started it", out.Container)
		return nil
	}
	return remove(ctx, r, out.Container, in.StopTimeout)
}

func start(ctx context.Context, r runner.Runner, in StartInput) (App, error) {
	if err := in.check(); err != nil {
		return App{}, err
	}
	app := in.app()
	quiet := dockerkit.On(r)
	if st, err := quiet.Inspect(ctx, app.Container); err == nil {
		// The name holds the release, but only a container lath started for
		// this app, from this image, is ours to keep or clear.
		if err := owned(ctx, quiet, app.Container, in); err != nil {
			return App{}, err
		}
		if st.Running {
			action.Logf(ctx, "%s is already running %s; keeping it as it is (its settings are not changed)", app.Container, r.Describe())
			return app, nil
		}
		// Left by an attempt that crashed or a container that exited: the
		// name is ours (it holds the release), so clear it and start again.
		if err := quiet.Remove(ctx, app.Container); err != nil {
			return App{}, fmt.Errorf("docker.start: clearing the stopped %s: %w", app.Container, err)
		}
	}
	action.Logf(ctx, "starting %s %s", app.Container, r.Describe())
	if err := dockerkit.On(r).WithOutput(action.Log(ctx)).Run(ctx, in.options()); err != nil {
		return App{}, fmt.Errorf("docker.start: %w", err)
	}
	app.Created = true
	return app, nil
}

// ErrNotOurs: a container with the release's name exists that lath did not
// start for this app from this image.
var ErrNotOurs = errors.New("docker.start: the container's name is taken")

type notOurs struct{ name, why string }

func (n notOurs) Error() string {
	return fmt.Sprintf("%v: %s %s; remove it by hand, or deploy under another Release", ErrNotOurs, n.name, n.why)
}
func (n notOurs) Unwrap() error   { return ErrNotOurs }
func (n notOurs) Permanent() bool { return true }

// owned checks that an existing container of this name carries this app's
// label and runs in.Image.
func owned(ctx context.Context, c dockerkit.Client, name string, in StartInput) error {
	got, err := c.InspectField(ctx, name, `{{index .Config.Labels "`+AppLabel+`"}}|{{.Config.Image}}`)
	if err != nil {
		return fmt.Errorf("docker.start: inspecting %s: %w", name, err)
	}
	app, image, _ := strings.Cut(got, "|")
	switch {
	case app != in.Name:
		return notOurs{name, fmt.Sprintf("was not started by lath for %s (label %s=%q)", in.Name, AppLabel, app)}
	case image != string(in.Image):
		return notOurs{name, fmt.Sprintf("runs %s, not %s", image, in.Image)}
	}
	return nil
}

// remove stops and removes a container, treating "not there" as done.
func remove(ctx context.Context, r runner.Runner, name string, grace time.Duration) error {
	if name == "" {
		return nil
	}
	c := dockerkit.On(r)
	if _, err := c.Inspect(ctx, name); err != nil {
		names, lerr := c.Names(ctx, name, "--all")
		if lerr == nil && !contains(names, name) {
			return nil // already gone
		}
		return fmt.Errorf("docker: inspecting %s: %w", name, err)
	}
	if err := c.Stop(ctx, name, grace); err != nil {
		return fmt.Errorf("docker: stopping %s: %w", name, err)
	}
	if err := c.Remove(ctx, name); err != nil {
		return fmt.Errorf("docker: removing %s: %w", name, err)
	}
	action.Logf(ctx, "stopped and removed %s", name)
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// HealthInput is a container to wait for.
type HealthInput struct {
	App App `json:"app"`
	// Probe, when set, is a URL that must answer 2xx; "%s" in it is replaced
	// by the container name. Empty uses the image's HEALTHCHECK, or Settle of
	// uptime when it declares none. The URL is fetched from the machine lath
	// runs on, so a container name in it resolves only where that machine
	// shares the container's network; for a container on another machine
	// (On set) use a published address, or the HEALTHCHECK.
	Probe string `json:"probe,omitempty"`
	// Timeout is how long to wait in all; zero is DefaultHealthTimeout.
	Timeout time.Duration `json:"timeout,omitempty"`
	// Settle is the uptime that counts as working with no HEALTHCHECK; zero
	// is DefaultSettle.
	Settle time.Duration `json:"settle,omitempty"`
}

// ErrUnhealthy is the error of a container that will not get better by
// waiting: unhealthy, exited or crash-looping. It is permanent, so the flow
// does not retry it.
var ErrUnhealthy = errors.New("docker: container is not working")

// unhealthy is permanent to workflow.IsPermanent, which accepts any error
// with a Permanent() bool method.
type unhealthy struct{ msg string }

func (u unhealthy) Error() string   { return u.msg }
func (u unhealthy) Unwrap() error   { return ErrUnhealthy }
func (u unhealthy) Permanent() bool { return true }

// WaitHealthy waits until a started container works: its HEALTHCHECK says
// healthy, or (with none) it stays up for Settle, or the Probe URL answers.
// It changes nothing, so it is safe to run again; a dry run says what it
// would wait for and returns at once, because the container does not exist
// in a rehearsal.
//
// It is not made with action.Read, although it only looks: a read-only call
// runs for real in a rehearsal, and this one would wait for a container the
// rehearsal never started. Its undo does nothing instead, so undoing a deploy
// does not stop at it. It is declared keyed (WithKey) for the same reason: a
// try cut off by a crash made nothing either, so undo need not refuse it.
var WaitHealthy = action.New("docker.wait-healthy", func(ctx context.Context, in HealthInput) (App, error) {
	return waitHealthy(ctx, where.On(in.App.On), in, time.Now)
}).WithDryRun(func(ctx context.Context, in HealthInput) (App, error) {
	how := "its HEALTHCHECK, or uptime when it declares none"
	if in.Probe != "" {
		how = strings.ReplaceAll(in.Probe, "%s", in.App.Container)
	}
	action.Logf(ctx, "would wait for %s to work (%s), up to %s", in.App.Container, how, orDefault(in.Timeout, DefaultHealthTimeout))
	return in.App, nil
}).WithUndo(func(context.Context, HealthInput, App) error { return nil }).WithKey()

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func waitHealthy(ctx context.Context, r runner.Runner, in HealthInput, now func() time.Time) (App, error) {
	name := in.App.Container
	if name == "" {
		return App{}, fmt.Errorf("docker.wait-healthy: App.Container is required")
	}
	timeout := orDefault(in.Timeout, DefaultHealthTimeout)
	action.Logf(ctx, "waiting for %s to work", name)
	if in.Probe != "" {
		url := strings.ReplaceAll(in.Probe, "%s", name)
		if err := wait.HTTPOK(ctx, url, wait.Timeout(timeout)); err != nil {
			if ctx.Err() != nil {
				return App{}, fmt.Errorf("docker.wait-healthy: %s: %w", name, err)
			}
			// Definite, as below: the probe ran its course and changed nothing.
			return App{}, unhealthy{fmt.Sprintf("docker.wait-healthy: %s did not answer %s: %v", name, url, err)}
		}
		return in.App, nil
	}
	settle := orDefault(in.Settle, DefaultSettle)
	interval := time.Second
	if settle < interval {
		interval = settle
	}
	c := dockerkit.On(r)
	var upSince time.Time
	// Restarts counted before this wait began (a container reused from an
	// earlier deploy may have restarted once, long ago) are not a crash loop.
	baseRestarts := -1
	err := wait.Until(ctx, func(ctx context.Context) (bool, error) {
		st, err := c.Inspect(ctx, name)
		if err != nil {
			return false, err
		}
		if baseRestarts < 0 {
			baseRestarts = st.RestartCount
		}
		// A restart resets health to starting, so a crash loop is looked
		// for first, or a container with a healthcheck would loop unseen
		// until the timeout.
		if st.Restarting || st.RestartCount > baseRestarts {
			return false, unhealthy{fmt.Sprintf("%s is crash-looping (%d restart(s), last exit %d)", name, st.RestartCount, st.ExitCode)}
		}
		switch st.Health {
		case dockerkit.HealthUnhealthy:
			return false, unhealthy{name + " reports unhealthy"}
		case dockerkit.HealthHealthy:
			return true, nil
		case dockerkit.HealthStarting:
			return false, nil
		}
		switch {
		case !st.Running && st.ExitCode != 0:
			return false, unhealthy{fmt.Sprintf("%s exited with code %d", name, st.ExitCode)}
		case !st.Running:
			upSince = time.Time{}
			return false, nil
		}
		// One reading per look, so the first look can never count as uptime.
		t := now()
		if upSince.IsZero() {
			upSince = t
		}
		return t.Sub(upSince) >= settle, nil
	}, wait.Timeout(timeout), wait.Interval(interval))
	if err != nil {
		var u unhealthy
		if errors.As(err, &u) {
			return App{}, u
		}
		if ctx.Err() != nil {
			return App{}, fmt.Errorf("docker.wait-healthy: %s: %w", name, err)
		}
		// A definite answer, not an unknown one: the wait ran its course, and
		// a wait changes nothing, so undo need not stop at this call.
		return App{}, unhealthy{fmt.Sprintf("docker.wait-healthy: %s did not start working: %v", name, err)}
	}
	action.Logf(ctx, "%s works", name)
	return in.App, nil
}

// StopInput names the release to keep.
type StopInput struct {
	// Keep is the current release; every other container whose name starts
	// with Keep.Prefix is stopped and removed.
	Keep App `json:"keep"`
	// Drain is how long to wait before stopping, so in-flight requests on
	// the old release finish.
	Drain time.Duration `json:"drain,omitempty"`
	// Grace is how long each container gets to exit; zero is docker's
	// default.
	Grace time.Duration `json:"grace,omitempty"`
}

// Retired lists the containers StopPrevious stopped and removed.
type Retired struct {
	Containers []string `json:"containers"`
}

// StopPrevious retires the previous releases: every container named
// <Keep.Prefix><release> that carries AppLabel for this app, except
// Keep.Container. A container started another way, or another app's whose
// name shares the prefix, is left alone. Run it last, once the new release
// works, so there is never a moment with nothing serving. It refuses an
// empty prefix, so it can never stop containers it does not own. Running it
// again finds nothing left to stop. It has no undo: the old containers are
// removed, and their release is brought back by deploying it again.
//
// A dry run lists what it would retire, and still rehearses when the machine
// cannot answer.
var StopPrevious = action.New("docker.stop-previous", func(ctx context.Context, in StopInput) (Retired, error) {
	return stopPrevious(ctx, where.On(in.Keep.On), in, false)
}).WithDryRun(func(ctx context.Context, in StopInput) (Retired, error) {
	return stopPrevious(ctx, where.On(in.Keep.On), in, true)
})

func stopPrevious(ctx context.Context, r runner.Runner, in StopInput, dry bool) (Retired, error) {
	prefix := in.Keep.Prefix
	if prefix == "" || in.Keep.Container == "" {
		return Retired{}, fmt.Errorf("docker.stop-previous: Keep needs a Prefix and a Container, so it cannot stop containers it does not own")
	}
	if !strings.HasPrefix(in.Keep.Container, prefix) {
		return Retired{}, fmt.Errorf("docker.stop-previous: %s does not start with %s", in.Keep.Container, prefix)
	}
	c := dockerkit.On(r)
	names, err := c.Names(ctx, prefix, "--all", "--filter", "label="+AppLabel+"="+strings.TrimSuffix(prefix, nameSeparator))
	if err != nil {
		if dry {
			action.Logf(ctx, "cannot list containers here (%v); a real run would retire every %s* but %s", err, prefix, in.Keep.Container)
			return Retired{}, nil
		}
		return Retired{}, fmt.Errorf("docker.stop-previous: %w", err)
	}
	var old []string
	for _, n := range names {
		// docker's name filter matches anywhere in the name, so check the
		// prefix here: a filter match alone is not ownership. A rest with a
		// separator in it is another app's (api-worker-x is not a release
		// of api), since Start refuses a release with one.
		rest, own := strings.CutPrefix(n, prefix)
		if n != in.Keep.Container && own && !strings.Contains(rest, nameSeparator) {
			old = append(old, n)
		}
	}
	if dry {
		if len(old) == 0 {
			action.Logf(ctx, "would retire nothing: no %s* but %s", prefix, in.Keep.Container)
		}
		for _, n := range old {
			action.Logf(ctx, "would stop and remove %s %s", n, r.Describe())
		}
		return Retired{Containers: old}, nil
	}
	if len(old) > 0 && in.Drain > 0 {
		action.Logf(ctx, "draining for %s", in.Drain)
		select {
		case <-ctx.Done():
			return Retired{}, ctx.Err()
		case <-time.After(in.Drain):
		}
	}
	out := Retired{Containers: []string{}}
	for _, n := range old {
		if err := remove(ctx, r, n, in.Grace); err != nil {
			return out, fmt.Errorf("docker.stop-previous: %w", err)
		}
		out.Containers = append(out.Containers, n)
	}
	return out, nil
}

// RunOnceInput is a one-off command in a fresh container, such as a
// database migration.
type RunOnceInput struct {
	Image   Image             `json:"image"`
	Cmd     []string          `json:"cmd"`
	Network string            `json:"network,omitempty"`
	EnvFile string            `json:"env_file,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	On      ssh.Host          `json:"on,omitzero"`
}

func (in RunOnceInput) options() dockerkit.RunOptions {
	return dockerkit.RunOptions{Image: string(in.Image), Cmd: in.Cmd, Network: in.Network, EnvFile: in.EnvFile, Env: in.Env, Remove: true}
}

// RunOnce runs a command in a throwaway container and fails when it exits
// non-zero. It may run again after a crash, so the command must be safe to
// repeat (a migration tool that skips applied migrations is). No undo.
var RunOnce = action.New("docker.run-once", func(ctx context.Context, in RunOnceInput) (struct{}, error) {
	return runOnce(ctx, where.On(in.On), in)
}).WithDryRun(func(ctx context.Context, in RunOnceInput) (struct{}, error) {
	if in.Image == "" || len(in.Cmd) == 0 {
		return struct{}{}, fmt.Errorf("docker.run-once: Image and Cmd are required")
	}
	action.Logf(ctx, "would run %s: %s", where.On(in.On).Describe(),
		proc.CommandLine(dockerkit.Program, in.options().RunArgs()...))
	return struct{}{}, nil
})

func runOnce(ctx context.Context, r runner.Runner, in RunOnceInput) (struct{}, error) {
	if in.Image == "" || len(in.Cmd) == 0 {
		return struct{}{}, fmt.Errorf("docker.run-once: Image and Cmd are required")
	}
	action.Logf(ctx, "running %s in %s %s", strings.Join(in.Cmd, " "), in.Image, r.Describe())
	if err := dockerkit.On(r).WithOutput(action.Log(ctx)).Run(ctx, in.options()); err != nil {
		return struct{}{}, fmt.Errorf("docker.run-once: %w", err)
	}
	return struct{}{}, nil
}
