package flowrun

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ubgo/lath/action"
	workflow "github.com/ubgo/workflow"
	"github.com/ubgo/workflow/filestore"
)

func withLog(ctx context.Context, e *env) context.Context { return action.WithLog(ctx, e.errw) }

// stepping adds the tui's stepper: before each call runs (calls already
// saved are not run, so they do not stop), it asks whether to run it, run
// the rest, or stop. Stopping cancels the pass; a real run stays resumable.
func (e *env) stepping(ctx context.Context, step bool, opts []workflow.InlineOption) (context.Context, []workflow.InlineOption, context.CancelFunc) {
	if !step {
		return ctx, opts, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	return ctx, append(opts, workflow.Hook(workflow.Hooks{Before: e.stepper(ctx, cancel)})), cancel
}

// stepper asks before each call; ctx is the pass, which cancel stops. A call
// whose Before saw the pass stop is not run and not saved as started, so the
// resume makes it as if for the first time.
func (e *env) stepper(ctx context.Context, cancel context.CancelFunc) func(context.Context, workflow.CallInfo) context.Context {
	// Calls in workflow.Go branches reach the stepper from several
	// goroutines: one prompt at a time, each answer read by the call that
	// asked, and a stop seen by every call still waiting to ask.
	var mu sync.Mutex
	going, stopped := false, false
	return func(c context.Context, info workflow.CallInfo) context.Context {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return c
		}
		if !going {
			what := info.Key
			if info.Action != "" {
				what += " (" + info.Action + ")"
			}
			if info.Try > 0 {
				what += fmt.Sprintf(", try %d", info.Try+1)
			}
			for {
				ans, err := e.readLine(c, fmt.Sprintf("next: %s   [enter] run  [c] run the rest  [q] stop: ", what))
				ans = strings.ToLower(ans)
				if err != nil && ctx.Err() == nil && c.Err() != nil {
					// Only this call ended while it was asked about (a
					// failed sibling branch): not a stop.
					return c
				}
				if err != nil || ans == "q" {
					stopped = true
					cancel()
					return c
				}
				if ans == "c" {
					going = true
				}
				if ans == "" || ans == "c" {
					break
				}
				// Anything else (n, stop, a slip of the finger) runs
				// nothing: ask again.
				_, _ = fmt.Fprintf(e.errw, "%q is not an answer; enter runs this call, c runs the rest, q stops\n", ans)
			}
		}
		return c
	}
}

// replay is the tui after a real run ends: one call (and everything after
// it) can be run again, which is a reset of the run from that call.
func (e *env) replay(ctx context.Context, store *filestore.Store, f Flow, in any, id workflow.RunID, code int, err error) (int, error) {
	if ctx.Err() != nil {
		return code, err
	}
	if err != nil {
		_, _ = fmt.Fprintln(e.errw, "lath:", err)
	}
	v, verr := store.View(ctx, id)
	if verr != nil || v.Status == workflow.StatusWaiting || v.Status == workflow.StatusRunning {
		return code, nil
	}
	keys := callKeys(v)
	for {
		key, rerr := e.readLine(ctx, fmt.Sprintf("run a call again, and all after it? (one of %v; empty or q to quit): ", keys))
		if rerr != nil && ctx.Err() != nil {
			return ExitStopped, nil
		}
		if rerr != nil || key == "" || key == "q" {
			return code, nil // the run has ended; quitting keeps its code
		}
		if slices.Contains(keys, key) {
			return e.applyOn(ctx, store, f, in, id, key, true)
		}
		_, _ = fmt.Fprintf(e.errw, "no call %q in this run\n", key)
	}
}
