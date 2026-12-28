// Package action is lath's unit of reusable work: one job with a permanent
// name, a typed input and output, and optionally a dry run and an undo.
//
// An action knows nothing about flows. It takes a plain context.Context, so
// any Go program can call it, and its tests need no engine. A flow passes it
// to workflow.Do, which finds the optional methods by type assertion:
//
//	commit, err := workflow.Do(ctx, "commit", git.ResolveCommit, git.Here)
//
// This package imports only the standard library, and never imports
// github.com/ubgo/workflow: the seam is structural. The methods below are
// exactly the ones workflow.Do (Name, Run, CanDryRun, DryRun, ReadOnly,
// Keyed) and the undo library (CanUndo, Undo) look for.
//
// Rules every action keeps:
//
//   - Input and output are plain data, saved as JSON. A machine is passed as
//     data (an ssh.Host), never as a live connection.
//   - Safe to run twice: after a crash nobody knows whether a call finished,
//     so it runs again. "Create" must mean "find it or create it".
//   - It either rehearses (WithDryRun), only reads (Read), or a dry run stops
//     at it. It never does the real thing in a rehearsal.
//   - A secret travels by reference and is read when the action runs; a
//     secret value is never part of an input or output.
package action

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// ErrNoRun is the error of an Action made with a nil function. A zero Action
// fails rather than panicking, so a forgotten constructor is a message in the
// run's history, not a crash of the process that runs it.
var ErrNoRun = errors.New("action: no function to run")

// ErrNoUndo is returned by Undo on an action that has none. CanUndo says so
// first; the error exists so a caller that skipped the check still fails.
var ErrNoUndo = errors.New("action: no undo")

// Action is one reusable job, from In to Out. The zero value is not useful;
// make one with New or Read.
//
// Every method has a value receiver and every With method returns a copy, so
// an Action is safe to share between goroutines and to derive variants from.
type Action[In, Out any] struct {
	name     string
	run      func(context.Context, In) (Out, error)
	dry      func(context.Context, In) (Out, error)
	undo     func(context.Context, In, Out) error
	readOnly bool
	keyed    bool
}

// New names a job. The name is permanent: history, logs, the undo of an old
// run and later tools find the action by it, so renaming one orphans every
// run that used it.
func New[In, Out any](name string, run func(context.Context, In) (Out, error)) Action[In, Out] {
	return Action[In, Out]{name: name, run: run}
}

// Read names a job that changes nothing (reading a commit, inspecting an
// image). A dry run runs it for real, because what it reads is what makes
// the rest of the rehearsal true, and a reset does not warn about running it
// again.
func Read[In, Out any](name string, run func(context.Context, In) (Out, error)) Action[In, Out] {
	return Action[In, Out]{name: name, run: run, readOnly: true}
}

// WithDryRun gives the job a rehearsal: it says what it would do (through
// Log) and returns a stand-in result, so the rest of the flow can be
// rehearsed. It must not write, mutate a network resource or provision
// anything.
func (a Action[In, Out]) WithDryRun(fn func(context.Context, In) (Out, error)) Action[In, Out] {
	a.dry = fn
	return a
}

// WithUndo gives the job a way to remove what it made, from the input it got
// and the output it returned. Undo is never automatic: `lath undo <run>` calls
// it, newest first.
func (a Action[In, Out]) WithUndo(fn func(context.Context, In, Out) error) Action[In, Out] {
	a.undo = fn
	return a
}

// WithKey declares that the job sends workflow.CallKey to its provider as an
// idempotency key, so running it again after a crash or a reset is deduped by
// the provider. It is the author's promise; a reset warns about every finished
// effect whose action does not make it.
func (a Action[In, Out]) WithKey() Action[In, Out] {
	a.keyed = true
	return a
}

// Name is the action's permanent name.
func (a Action[In, Out]) Name() string { return a.name }

// Run does the work.
func (a Action[In, Out]) Run(ctx context.Context, in In) (Out, error) {
	if a.run == nil {
		var zero Out
		return zero, fmt.Errorf("%s: %w", a.name, ErrNoRun)
	}
	return a.run(ctx, in)
}

// CanDryRun reports whether the job can be rehearsed: it has a dry run, or it
// only reads.
func (a Action[In, Out]) CanDryRun() bool { return a.dry != nil || a.readOnly }

// DryRun rehearses the job: its dry run, or the job itself when it only
// reads. A job that can do neither fails here rather than doing the real
// thing.
func (a Action[In, Out]) DryRun(ctx context.Context, in In) (Out, error) {
	switch {
	case a.dry != nil:
		return a.dry(ctx, in)
	case a.readOnly:
		return a.Run(ctx, in)
	}
	var zero Out
	return zero, fmt.Errorf("%s: no dry run, and it is not read-only", a.name)
}

// ReadOnly reports whether the job only reads (made with Read).
func (a Action[In, Out]) ReadOnly() bool { return a.readOnly }

// Keyed reports whether the job sends its call key to its provider
// (WithKey).
func (a Action[In, Out]) Keyed() bool { return a.keyed }

// CanUndo reports whether the job has an undo.
func (a Action[In, Out]) CanUndo() bool { return a.undo != nil }

// Undo removes what the job made.
func (a Action[In, Out]) Undo(ctx context.Context, in In, out Out) error {
	if a.undo == nil {
		return fmt.Errorf("%s: %w", a.name, ErrNoUndo)
	}
	return a.undo(ctx, in, out)
}

type logKey struct{}

// WithLog returns a context whose actions write what they do, and in a dry
// run what they would do, to w. The lath command sets it to the terminal.
func WithLog(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, logKey{}, w)
}

// Log is where an action writes what it does: the writer WithLog set, or
// io.Discard. Never nil, so an action can always write.
func Log(ctx context.Context) io.Writer {
	if w, ok := ctx.Value(logKey{}).(io.Writer); ok && w != nil {
		return w
	}
	return io.Discard
}

// Logf writes one line to Log(ctx).
func Logf(ctx context.Context, format string, args ...any) {
	_, _ = fmt.Fprintf(Log(ctx), format+"\n", args...)
}
