package flowrun

import (
	"context"
	"fmt"

	"github.com/ubgo/lath/action"
	workflow "github.com/ubgo/workflow"
	"github.com/ubgo/workflow/filestore"
	"github.com/ubgo/workflow/journal"
)

func withLog(ctx context.Context, e *env) context.Context { return action.WithLog(ctx, e.errw) }

// stepping adds the tui's stepper: before each call runs (calls already
// saved are not run, so they do not stop), it asks whether to run it, run
// the rest, or stop. Stopping cancels the pass; a real run stays resumable.
func (e *env) stepping(ctx context.Context, step bool, opts []workflow.InlineOption) (context.Context, []workflow.InlineOption) {
	if !step {
		return ctx, opts
	}
	ctx, cancel := context.WithCancel(ctx)
	going := false
	stepper := func(c context.Context, info workflow.CallInfo, next func(context.Context) error) error {
		if !going && info.Kind != journal.KindBody { // the body is not a call
			what := info.Key
			if info.Action != "" {
				what += " (" + info.Action + ")"
			}
			if info.Try > 0 {
				what += fmt.Sprintf(", try %d", info.Try+1)
			}
			ans, err := e.readLine(fmt.Sprintf("next: %s   [enter] run  [c] run the rest  [q] stop: ", what))
			switch {
			case err != nil || ans == "q":
				cancel()
				return context.Canceled
			case ans == "c":
				going = true
			}
		}
		return next(c)
	}
	return ctx, append(opts, workflow.Intercept(stepper))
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
	key, rerr := e.readLine(fmt.Sprintf("run a call again, and all after it? (one of %v; empty to quit): ", callKeys(v)))
	if rerr != nil || key == "" {
		return code, nil
	}
	return e.applyOn(ctx, store, f, in, id, key, true)
}
