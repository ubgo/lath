package flowrun

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ubgo/lath/kit/ssh"
	workflow "github.com/ubgo/workflow"
	"github.com/ubgo/workflow/journal"
)

// Flow is a flow the command can run. Make one with Define or Of. It is
// sealed: the methods that run it are this package's.
type Flow interface {
	// Name is the flow's permanent name, saved with every run.
	Name() string
	sealed() flowOps
}

// flowOps is what the command needs from a flow whose types it does not know.
type flowOps struct {
	parse       func(args []string) (any, error)
	decode      func(b []byte) (any, error)
	exec        func(ctx context.Context, in any, opts ...workflow.InlineOption) (any, error)
	checkSignal func(name string, payload []byte) error
	err         func() error
}

type flowOf[In, Out any] struct{ fl workflow.Flow[In, Out] }

// Of runs a flow made with workflow.Define, keeping its options (the signals
// it accepts, its version).
func Of[In, Out any](fl workflow.Flow[In, Out]) Flow { return flowOf[In, Out]{fl} }

// Define is Of(workflow.Define(name, fn)), for a flow function with no
// options. The generated dispatcher uses it for an exported flow function.
func Define[In, Out any](name string, fn func(workflow.Ctx, In) (Out, error)) Flow {
	return Of(workflow.Define(name, fn))
}

func (f flowOf[In, Out]) Name() string { return f.fl.Name() }

func (f flowOf[In, Out]) sealed() flowOps {
	return flowOps{
		parse: func(args []string) (any, error) { return parseInput[In](args) },
		decode: func(b []byte) (any, error) {
			var in In
			if err := json.Unmarshal(b, &in); err != nil {
				return nil, fmt.Errorf("the input of flow %s: %w", f.fl.Name(), err)
			}
			return in, nil
		},
		exec: func(ctx context.Context, in any, opts ...workflow.InlineOption) (any, error) {
			return workflow.RunInline(ctx, f.fl, in.(In), opts...)
		},
		checkSignal: f.fl.CheckSignal,
		err:         f.fl.Err,
	}
}

// Target is an input that names the machine its flow changes. A run that
// changes something holds kit/lock's flock at Path on Host for as long as it
// runs, so two deploys to one machine never run at once, whoever starts
// them. An input that is not a Target is locked per flow on this machine.
// LockOn must have a value receiver: the input is passed by value, so a
// pointer-receiver LockOn is not seen and only this machine's lock is taken.
type Target interface {
	LockOn() (host ssh.Host, path string)
}

// startInput is the saved input of a run, as JSON.
func startInput(v journal.View) ([]byte, error) {
	if c := v.InputCodec; c != "" && c != journal.JSONCodec {
		return nil, fmt.Errorf("run %s: its input is in codec %q, which lath cannot read", v.Run, c)
	}
	if len(v.StartInput) == 0 {
		return []byte("null"), nil
	}
	return v.StartInput, nil
}
