// Package docker holds the docker actions a flow calls with workflow.Do:
// build and push an image, start a release's container, wait until it works,
// retire the previous release, and run a one-off command.
//
// Every action takes its machine as data (On, an ssh.Host; the zero Host is
// this machine), so its input can be saved and the call run again after a
// crash. Commands go through github.com/ubgo/lath/kit/docker.
//
// Inputs and outputs are saved in the run's history on disk. Never put a
// secret in an input: pass an env file path (EnvFile) instead of Env values,
// which are also printed in full by a dry run.
package docker

import (
	"context"
	"errors"
	"fmt"

	"github.com/ubgo/lath/action"
	dockerkit "github.com/ubgo/lath/kit/docker"
	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/runner"
	"github.com/ubgo/lath/kit/ssh"

	"github.com/ubgo/lath/actions/internal/where"
)

// Image is a full image reference, repository and tag.
type Image string

// BuildInput describes one image build.
type BuildInput struct {
	// Repository is the image name without the tag, e.g.
	// "registry.example.com/shop".
	Repository string `json:"repository"`
	// Tag names this build. Use the commit (git.Commit.Short), so a release
	// can be found, rolled back to and never silently overwritten.
	Tag string `json:"tag"`
	// Context is the build context directory; empty is ".".
	Context string `json:"context,omitempty"`
	// Dockerfile is relative to Context; empty is docker's default.
	Dockerfile string `json:"dockerfile,omitempty"`
	// Args are --build-arg values. Never a credential: build arguments are
	// kept in the image's history.
	Args map[string]string `json:"args,omitempty"`
	// Labels are --label values.
	Labels map[string]string `json:"labels,omitempty"`
	// On is where docker runs; the zero Host is this machine.
	On ssh.Host `json:"on,omitzero"`
}

func (in BuildInput) options() (dockerkit.BuildOptions, error) {
	if in.Repository == "" || in.Tag == "" {
		return dockerkit.BuildOptions{}, fmt.Errorf("docker.build: Repository and Tag are required")
	}
	ctxDir := in.Context
	if ctxDir == "" {
		ctxDir = "."
	}
	return dockerkit.BuildOptions{
		Tag:        dockerkit.Reference(in.Repository, in.Tag),
		Context:    ctxDir,
		Dockerfile: in.Dockerfile,
		Args:       in.Args,
		Labels:     in.Labels,
	}, nil
}

// Built is what Build made.
type Built struct {
	// Image is the reference built.
	Image Image `json:"image"`
	// Created is true when the tag was not there before Build ran, so the
	// image is this run's to remove.
	Created bool `json:"created,omitempty"`
}

// Build builds an image and returns its reference. Building the same tag
// again is safe: docker reuses its cache.
//
// Its undo removes the image only when Build created the tag: a tag that
// was there before (a redeploy, a rollback to an earlier commit) is kept. An
// image already gone counts as removed, and one a container still uses is
// kept, never forced: undo removes this run's containers first, so that
// container is another deploy's.
//
// It is declared keyed (WithKey): the tag names what it makes, so a try a
// crash cut off and the try after it make one image. That later try finds
// the tag there and does not claim it, so the undo keeps it and says so.
var Build = action.New("docker.build", func(ctx context.Context, in BuildInput) (Built, error) {
	return build(ctx, where.On(in.On), in)
}).WithDryRun(dryBuild).WithUndo(func(ctx context.Context, in BuildInput, out Built) error {
	return unbuild(ctx, where.On(in.On), out)
}).WithKey()

func unbuild(ctx context.Context, r runner.Runner, out Built) error {
	if !out.Created {
		action.Logf(ctx, "kept image %s: it was there before this run built it", out.Image)
		return nil
	}
	return removeImage(ctx, r, out.Image)
}

func build(ctx context.Context, r runner.Runner, in BuildInput) (Built, error) {
	opts, err := in.options()
	if err != nil {
		return Built{}, err
	}
	d := dockerkit.On(r)
	_, err = d.InspectImage(ctx, opts.Tag)
	created := errors.Is(err, dockerkit.ErrNoSuchImage)
	if err != nil && !created {
		return Built{}, fmt.Errorf("docker.build: %w", err)
	}
	action.Logf(ctx, "building %s %s", opts.Tag, r.Describe())
	if err := d.WithOutput(action.Log(ctx)).Build(ctx, opts); err != nil {
		return Built{}, fmt.Errorf("docker.build: %w", err)
	}
	return Built{Image: Image(opts.Tag), Created: created}, nil
}

func dryBuild(ctx context.Context, in BuildInput) (Built, error) {
	opts, err := in.options()
	if err != nil {
		return Built{}, err
	}
	action.Logf(ctx, "would run %s: %s", where.On(in.On).Describe(),
		proc.CommandLine(dockerkit.Program, opts.BuildArgs()...))
	return Built{Image: Image(opts.Tag)}, nil
}

func removeImage(ctx context.Context, r runner.Runner, img Image) error {
	if img == "" {
		return nil
	}
	err := dockerkit.On(r).RemoveImage(ctx, string(img))
	if errors.Is(err, dockerkit.ErrNoSuchImage) {
		return nil
	}
	if errors.Is(err, dockerkit.ErrImageInUse) {
		// Undo runs newest first, so a container this run started is gone
		// by now: the one holding the image is another deploy's (a redeploy
		// of the same commit found it running), and the image is its too.
		action.Logf(ctx, "kept image %s: a container this run did not start still uses it", img)
		return nil
	}
	if err != nil {
		return fmt.Errorf("docker.build undo: %w", err)
	}
	action.Logf(ctx, "removed image %s", img)
	return nil
}

// PushInput is an image to publish.
type PushInput struct {
	Image Image    `json:"image"`
	On    ssh.Host `json:"on,omitzero"`
}

// Push publishes an image to its registry. Pushing the same image again is
// safe. It has no undo: a registry keeps what was pushed, and deleting a tag
// others may have pulled is a decision for a person.
var Push = action.New("docker.push", func(ctx context.Context, in PushInput) (Image, error) {
	return push(ctx, where.On(in.On), in)
}).WithDryRun(func(ctx context.Context, in PushInput) (Image, error) {
	if in.Image == "" {
		return "", fmt.Errorf("docker.push: Image is required")
	}
	action.Logf(ctx, "would push %s %s", in.Image, where.On(in.On).Describe())
	return in.Image, nil
})

func push(ctx context.Context, r runner.Runner, in PushInput) (Image, error) {
	if in.Image == "" {
		return "", fmt.Errorf("docker.push: Image is required")
	}
	action.Logf(ctx, "pushing %s %s", in.Image, r.Describe())
	if err := dockerkit.On(r).WithOutput(action.Log(ctx)).Push(ctx, string(in.Image)); err != nil {
		return "", fmt.Errorf("docker.push: %w", err)
	}
	return in.Image, nil
}
