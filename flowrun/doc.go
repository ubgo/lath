// Package flowrun runs the flows of a lath definition in the lath process:
// what `lath run <flow>`, `runs`, `resume`, `send`, `undo` and `tui` do once
// the definition is built. The generated dispatcher calls Main; nothing else
// needs to.
//
// A flow is a Go function, func(workflow.Ctx, In) (Out, error), whose calls
// (workflow.Do with lath's actions) are saved as it runs:
//
//   - `lath run deploy prod` rehearses it: every action says what it would
//     do, and nothing is written, not even the run's history.
//   - `lath run deploy prod --apply` runs it for real, saving each call
//     under .lath/runs/<run>/ (workflow/filestore), and holds a lock so two
//     runs of one flow, or two deploys to one Target, never run at once.
//   - `lath resume <run>` continues a run that stopped: a waiting run as it
//     stands, a failed one again from the call that failed (or --from a
//     call). Finished calls are not done again.
//   - `lath send <run> <signal> <value>` answers a run that waits, then
//     continues it.
//   - `lath undo <run>` undoes what a run made, newest first, through each
//     action's undo (workflow/undo).
//   - `lath tui <flow>` steps through a run one call at a time.
//
// The command, not the flow, decides where runs are kept: Config.Dir, else
// $LATH_RUNS, else .lath/runs. Run ids are <flow>-<UTC time>-<random>.
package flowrun
