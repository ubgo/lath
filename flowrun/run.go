package flowrun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ubgo/lath/action"
	workflow "github.com/ubgo/workflow"
	"github.com/ubgo/workflow/filestore"
	"github.com/ubgo/workflow/journal"
)

// Flags of `run` and `tui`.
const (
	applyFlag = "apply"
	runFlag   = "run"
)

// runVerb is `run <flow> [input...] [--apply] [--run=<id>]`, and `tui` with
// step set.
func (e *env) runVerb(ctx context.Context, args []string, step bool) (int, error) {
	apply, args, err := takeSwitch(args, applyFlag)
	if err != nil {
		return ExitUsage, err
	}
	id, named, args := takeFlag(args, runFlag)
	if len(args) == 0 {
		e.usage()
		return ExitUsage, usagef("which flow?")
	}
	f, ok := e.cfg.Flows[strings.ToLower(args[0])]
	if !ok {
		return ExitUsage, usagef("no flow %q", args[0])
	}
	in, err := f.sealed().parse(args[1:])
	if err != nil {
		return ExitUsage, err
	}
	if step && !e.tty {
		return ExitUsage, usagef("tui needs a terminal to step in")
	}
	if mode := os.Getenv(ModeEnv); mode != "" && apply {
		_, _ = fmt.Fprintf(e.errw, "lath: %s=%s: rehearsing, --apply ignored\n", ModeEnv, mode)
		apply = false
	}
	if named && id == "" {
		return ExitUsage, usagef("--run needs =<id>")
	}
	if !apply {
		return e.rehearse(ctx, f, in, id, step)
	}
	if id == "" {
		id = e.newRunID(f.Name())
	} else if st, err := e.storeOf(workflow.RunID(id)); err == nil {
		// A saved run goes on only through lath resume, which checks it is
		// the newest of its flow and says what it would do.
		_, verr := st.View(ctx, workflow.RunID(id))
		_ = st.Close()
		if verr == nil {
			return ExitUsage, usagef("run %s already exists; carry it on with: lath resume %s", id, id)
		}
	}
	return e.apply(ctx, f, in, workflow.RunID(id), "", step)
}

// newRunID is <flow>-<UTC time>-<random>: sorted by time in a listing, and
// unique when two runs start in one second.
func (e *env) newRunID(flow string) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	name := strings.NewReplacer(" ", ".", "/", ".").Replace(flow)
	return fmt.Sprintf("%s-%s-%s", name, e.now().UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

// rehearse is a dry run: in memory, so nothing is written, not even history.
func (e *env) rehearse(ctx context.Context, f Flow, in any, label string, step bool) (int, error) {
	_, _ = fmt.Fprintf(e.errw, "rehearsing %s (nothing is changed; --apply runs it)\n", f.Name())
	opts := []workflow.InlineOption{workflow.DryRun(), workflow.Observe(e.observer()), workflow.Answers(e.answers)}
	if label != "" {
		opts = append(opts, workflow.RunIDOf(workflow.RunID(label)))
	}
	ctx, opts, stop := e.stepping(ctx, step, opts)
	defer stop()
	out, err := f.sealed().exec(action.WithLog(ctx, e.errw), in, opts...)
	// Stopped by the person first: a stop at a prompt may end as waiting.
	if err != nil && ctx.Err() != nil {
		_, _ = fmt.Fprintln(e.errw, "rehearsal stopped")
		return ExitStopped, nil
	}
	var re *workflow.RunError
	if errors.As(err, &re) && re.Status == workflow.StatusWaiting {
		_, _ = fmt.Fprintf(e.errw, "the rehearsal stops here: a real run would wait (%v)\n", re.Err)
		return ExitOK, nil
	}
	if err != nil {
		if errors.Is(err, workflow.ErrNoDryRun) {
			_, _ = fmt.Fprintln(e.errw, "a call cannot be rehearsed: give its action a dry run, or make it read-only")
		}
		return ExitFailed, err
	}
	e.printOutput(out)
	_, _ = fmt.Fprintf(e.errw, "rehearsal done; run it with --apply\n")
	return ExitOK, nil
}

// apply runs (or continues, or resets) run id for real, on the file store,
// under the flow's lock.
func (e *env) apply(ctx context.Context, f Flow, in any, id workflow.RunID, resetFrom string, step bool) (int, error) {
	unlock, err := e.lock(ctx, f, in)
	if err != nil {
		return ExitInternal, err
	}
	defer unlock()
	store, err := e.store()
	if err != nil {
		return ExitInternal, err
	}
	defer func() { _ = store.Close() }()
	return e.applyOn(ctx, store, f, in, id, resetFrom, step)
}

func (e *env) applyOn(ctx context.Context, store *filestore.Store, f Flow, in any, id workflow.RunID, resetFrom string, step bool) (int, error) {
	opts := []workflow.InlineOption{workflow.Store(store), workflow.RunIDOf(id), workflow.Observe(e.observer()), workflow.Answers(e.answers)}
	if resetFrom != "" {
		opts = append(opts, workflow.ResetFrom(resetFrom))
		_, _ = fmt.Fprintf(e.errw, "run %s: again from %s\n", id, resetFrom)
	} else {
		_, _ = fmt.Fprintf(e.errw, "run %s (%s)\n", id, f.Name())
	}
	ctx, opts, stop := e.stepping(ctx, step, opts)
	defer stop()
	out, err := f.sealed().exec(action.WithLog(ctx, e.errw), in, opts...)
	code, rerr := e.report(ctx, store, id, out, err)
	if step && e.tty {
		return e.replay(ctx, store, f, in, id, code, rerr)
	}
	return code, rerr
}

// report says how a real run ended and what to do next.
func (e *env) report(ctx context.Context, store *filestore.Store, id workflow.RunID, out any, err error) (int, error) {
	if err == nil {
		e.printOutput(out)
		_, _ = fmt.Fprintf(e.errw, "run %s: done\n", id)
		return ExitOK, nil
	}
	if ctx.Err() != nil {
		// Stopped on purpose (q in the tui, Ctrl-C): not a fault, even when
		// the stop came at a prompt and the run was left waiting.
		_, _ = fmt.Fprintf(e.errw, "run %s: stopped; continue it with: lath resume %s\n", id, id)
		return ExitStopped, nil
	}
	var re *workflow.RunError
	if !errors.As(err, &re) {
		if errors.Is(err, workflow.ErrKeyConflict) {
			return ExitUsage, usagef("run %s already exists with another input; leave out --run, or pick another id: %v", id, err)
		}
		if errors.Is(err, workflow.ErrMisuse) || errors.Is(err, journal.ErrNotFound) {
			// A --from that names no call, an id the store refuses: a
			// mistake in the command line, not lath failing.
			return ExitUsage, usagef("run %s: %v", id, err)
		}
		return ExitInternal, err
	}
	switch re.Status {
	case workflow.StatusWaiting:
		_, _ = fmt.Fprintf(e.errw, "run %s: waiting (%v)\n", id, re.Err)
		if v, verr := store.View(ctx, id); verr == nil {
			for _, w := range v.Waits {
				if w.Signal != "" {
					_, _ = fmt.Fprintf(e.errw, "  answer it with: lath send %s %s <value>\n", id, w.Signal)
				}
			}
		}
		_, _ = fmt.Fprintf(e.errw, "  continue it with: lath resume %s\n", id)
		return ExitWaiting, nil
	case workflow.StatusFailed, workflow.StatusChanged:
		_, _ = fmt.Fprintf(e.errw, "run %s: %s: %v\n", id, re.Status, re.Err)
		if v, verr := store.View(ctx, id); verr == nil {
			if re.Status == workflow.StatusChanged {
				_, _ = fmt.Fprintf(e.errw, "  the flow's code no longer fits this run's history; once fixed: lath resume %s\n", id)
			} else if v.Anchor != "" {
				_, _ = fmt.Fprintf(e.errw, "  after fixing the cause: lath resume %s   (again from %s)\n", id, v.Anchor)
			} else {
				_, _ = fmt.Fprintf(e.errw, "  after fixing the cause: lath resume %s --from=<call>\n", id)
			}
		}
		_, _ = fmt.Fprintf(e.errw, "  or remove what it made: lath undo %s\n", id)
		return ExitFailed, nil
	default:
		_, _ = fmt.Fprintf(e.errw, "run %s: %s: %v\n", id, re.Status, re.Err)
		return ExitFailed, nil
	}
}

func (e *env) printOutput(out any) {
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		_, _ = fmt.Fprintf(e.out, "%v\n", out)
		return
	}
	_, _ = fmt.Fprintf(e.out, "%s\n", b)
}

// store opens the runs folder, made private to this user, with a .gitignore
// so a run's history (inputs, outputs, errors) is never committed by
// accident.
func (e *env) store() (*filestore.Store, error) {
	if err := e.runsDir(); err != nil {
		return nil, err
	}
	return filestore.Dir(e.dir), nil
}

// runsDir makes the runs folder when it is missing: private to the user, and
// ignored by git. A folder that exists (LATH_RUNS may name any) is used as it
// is: it may be a repository's root, where a .gitignore of * would hide the
// whole repository. It runs before the lock is taken in the folder, so lath
// makes it.
func (e *env) runsDir() error {
	if _, err := os.Stat(e.dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		return fmt.Errorf("the runs folder: %w", err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, ".gitignore"), []byte("*\n"), 0o600); err != nil {
		return fmt.Errorf("the runs folder: %w", err)
	}
	return nil
}

// observer prints each call as it is saved, and each change of the run.
func (e *env) observer() workflow.Observer {
	return func(o workflow.Observed) {
		r := o.Record
		if r.Key == "" {
			return // a change of the run's status; report says how it ended
		}
		what := r.Key
		if r.Action != "" {
			what += " (" + r.Action + ")"
		}
		switch {
		case r.Kind == journal.KindEvent:
			var line journal.EventLine
			if json.Unmarshal(r.Output, &line) == nil && line.Msg != "" {
				_, _ = fmt.Fprintf(e.errw, "  note  %s\n", line.Msg)
			}
		case r.Kind == journal.KindSignal:
			_, _ = fmt.Fprintf(e.errw, "  got   signal %s\n", r.ID)
		case r.Status == journal.StatusRunning:
			_, _ = fmt.Fprintf(e.errw, "  ...   %s\n", what)
		case r.Status == journal.StatusDone:
			_, _ = fmt.Fprintf(e.errw, "  ok    %s\n", what)
		case r.Status == journal.StatusRetry:
			_, _ = fmt.Fprintf(e.errw, "  retry %s: %s\n", what, errText(r))
		case r.Status == journal.StatusFailed:
			_, _ = fmt.Fprintf(e.errw, "  FAIL  %s: %s\n", what, errText(r))
		case r.Status == journal.StatusWaiting:
			_, _ = fmt.Fprintf(e.errw, "  wait  %s\n", what)
		}
	}
}

func errText(r journal.Record) string {
	if r.Err != nil {
		return r.Err.Msg
	}
	return "failed"
}

// answers asks the person at the terminal for a signal the run waits for.
// With nobody there the run parks, and `lath send` answers it later.
func (e *env) answers(ctx context.Context, w workflow.Waiting) ([]byte, error) {
	if !e.tty {
		return nil, workflow.ErrWaiting
	}
	if w.Event != "" {
		_, _ = fmt.Fprintf(e.errw, "%s\n", w.Event)
	}
	line, err := e.readLine(ctx, fmt.Sprintf("answer %s (JSON or text; empty leaves it waiting; q stops; \"q\" sends the text q): ", w.Signal))
	if line == "q" {
		e.stop() // as Ctrl-C: the run stops, lath exits 130
		return nil, context.Canceled
	}
	if err != nil || line == "" {
		return nil, workflow.ErrWaiting
	}
	return payloadOf(line), nil
}

// payloadOf reads a value typed by a person: JSON as it is, anything else as
// a JSON string.
func payloadOf(s string) []byte {
	if json.Valid([]byte(s)) {
		return []byte(s)
	}
	b, _ := json.Marshal(s)
	return b
}
