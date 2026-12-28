package flowrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ubgo/lath/actions/caddy"
	"github.com/ubgo/lath/actions/docker"
	workflow "github.com/ubgo/workflow"
	"github.com/ubgo/workflow/filestore"
	"github.com/ubgo/workflow/journal"
	"github.com/ubgo/workflow/undo"
)

// runsVerb is `runs [flow]`: the saved runs, oldest first. The flow is named
// as it is typed (`lath runs ops release`) or as it is saved (ops.release).
func (e *env) runsVerb(ctx context.Context, args []string) (int, error) {
	if len(args) > 0 {
		// A flow made with workflow.Define keeps the name given there, which
		// may differ from the command that runs it ("ops release").
		if f, ok := e.cfg.Flows[strings.Join(args, " ")]; ok {
			args = []string{f.Name()}
		} else {
			args = []string{strings.Join(args, ".")}
		}
	}
	store := filestore.Dir(e.dir)
	defer func() { _ = store.Close() }()
	ids, err := store.Runs()
	if err != nil {
		return ExitInternal, err
	}
	var views []journal.View
	code := ExitOK
	for _, id := range ids {
		v, err := store.View(ctx, id)
		if err != nil {
			// One damaged run must not hide the others.
			_, _ = fmt.Fprintf(e.errw, "lath: run %s cannot be read: %v\n", id, err)
			code = ExitInternal
			continue
		}
		if len(args) == 1 && !strings.EqualFold(v.Flow, args[0]) && string(v.Run) != args[0] {
			continue
		}
		views = append(views, v)
	}
	if len(views) == 0 {
		if code == ExitOK {
			_, _ = fmt.Fprintf(e.errw, "no runs in %s\n", e.dir)
		}
		return code, nil
	}
	slices.SortStableFunc(views, func(a, b journal.View) int { return a.Created.Compare(b.Created) })
	w := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "RUN\tFLOW\tSTATUS\tSTARTED\tNOTE")
	for _, v := range views {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", v.Run, v.Flow, v.Status, v.Created.Local().Format(time.DateTime), noteOf(v))
	}
	if err := w.Flush(); err != nil {
		return ExitInternal, err
	}
	return code, nil
}

// noteWidth is how much of an error the runs listing shows; lath resume
// --dry-run and the run's own output have all of it.
const noteWidth = 80

// oneLine is the first line of s, cut to width runes with "..." after.
func oneLine(s string, width int) string {
	s, _, cut := strings.Cut(s, "\n")
	if r := []rune(s); len(r) > width {
		return string(r[:width]) + "..."
	}
	if cut {
		return s + " ..."
	}
	return s
}

// noteOf is what a person should know about a run in a listing.
func noteOf(v journal.View) string {
	switch v.Status {
	case journal.RunWaiting:
		var on []string
		for _, w := range v.Waits {
			switch {
			case w.Signal != "":
				on = append(on, "signal "+w.Signal)
			case !w.Until.IsZero():
				on = append(on, "until "+w.Until.Local().Format(time.DateTime))
			default:
				on = append(on, w.Key)
			}
		}
		return "waits for " + strings.Join(on, ", ")
	case journal.RunFailed, journal.RunChanged:
		s := ""
		if v.Err != nil {
			s = oneLine(v.Err.Msg, noteWidth)
		}
		if v.Anchor != "" {
			s += " (at " + v.Anchor + ")"
		}
		return s
	}
	return ""
}

// open reads a run and finds its flow and input.
func (e *env) open(ctx context.Context, store *filestore.Store, id workflow.RunID) (journal.View, Flow, any, error) {
	v, err := store.View(ctx, id)
	if errors.Is(err, journal.ErrNotFound) {
		return v, nil, nil, usagef("no run %s in %s (lath runs lists them)", id, e.dir)
	}
	if err != nil {
		return v, nil, nil, err
	}
	f, ok := e.byName[v.Flow]
	if !ok {
		return v, nil, nil, usagef("run %s is of flow %q, which this definition no longer has", id, v.Flow)
	}
	b, err := startInput(v)
	if err != nil {
		return v, nil, nil, err
	}
	in, err := f.sealed().decode(b)
	if err != nil {
		return v, nil, nil, usagef("run %s: its input no longer fits flow %s: %v", id, f.Name(), err)
	}
	return v, f, in, nil
}

// refuseUnderMode refuses a verb that changes things while LATH_MODE asks
// for a rehearsal (lath plan, lath dry-run): resume has --dry-run for that,
// and send and undo have no rehearsal.
func refuseUnderMode(verb string) error {
	if mode := os.Getenv(ModeEnv); mode != "" {
		return usagef("%s=%s asks for a rehearsal, and lath %s changes things; unset it to %s for real", ModeEnv, mode, verb, verb)
	}
	return nil
}

// openCode is the exit code of an open error: a usage mistake (no such run,
// a definition that changed) or a store that could not be read.
func openCode(err error) int {
	if errors.Is(err, ErrUsage) {
		return ExitUsage
	}
	return ExitInternal
}

// Flags of resume, send and undo.
const (
	fromFlag     = "from"
	dryRunFlag   = "dry-run"
	noResumeFlag = "no-resume"
	skipFlag     = "skip"
	olderFlag    = "older"
)

// resumeVerb is `resume <run> [--from=<call>] [--dry-run]`.
//
// A failed run starts again from its anchor (the call that failed) or from
// --from; one with no anchor is refused until --from names the point. A
// waiting or changed run continues as it stands. Finished calls before the
// point are not done again.
func (e *env) resumeVerb(ctx context.Context, args []string) (int, error) {
	from, hasFrom, args := takeFlag(args, fromFlag)
	dry, args, err := takeSwitch(args, dryRunFlag)
	if err != nil {
		return ExitUsage, err
	}
	older, args, err := takeSwitch(args, olderFlag)
	if err != nil {
		return ExitUsage, err
	}
	if len(args) != 1 {
		return ExitUsage, usagef("resume takes one run id")
	}
	if hasFrom && from == "" {
		return ExitUsage, usagef("--from needs =<call>, e.g. --from=build#0")
	}
	id := workflow.RunID(args[0])
	if target, ok := undoTarget(id); ok {
		// An undo run undoes one effect; undo.Run finds it again from the
		// run it belongs to and carries on where it stopped.
		return ExitUsage, usagef("%s is an undo run; it carries on when lath undo runs again: lath undo %s", id, target)
	}
	store, err := e.storeOf(id)
	if err != nil {
		return openCode(err), err
	}
	defer func() { _ = store.Close() }()
	v, f, in, err := e.open(ctx, store, id)
	if err != nil {
		return openCode(err), err
	}
	switch v.Status {
	case journal.RunDone, journal.RunCancelled:
		if !hasFrom {
			_, _ = fmt.Fprintf(e.errw, "run %s is %s; nothing to resume (--from=<call> runs it again from a call)\n", id, v.Status)
			return ExitOK, nil
		}
	case journal.RunFailed:
		if !hasFrom {
			from = v.Anchor
		}
		if from == "" {
			return ExitUsage, usagef("run %s failed with no call to start again from; name one with --from=<call> (its calls: %s)", id, strings.Join(callKeys(v), ", "))
		}
	}
	if dry {
		return e.previewResume(ctx, store, v, from)
	}
	if err := refuseUnderMode("resume"); err != nil {
		return ExitUsage, err
	}
	unlock, err := e.lock(ctx, f, in)
	if err != nil {
		return ExitInternal, err
	}
	defer unlock()
	// The point to start from was chosen before the lock; another resume
	// may have moved the run on meanwhile, so choose again rather than
	// start a run that moved on from an old call.
	now, err := store.View(ctx, id)
	if err != nil {
		return ExitInternal, err
	}
	if now.Status != v.Status || now.Attempt != v.Attempt || now.Generation != v.Generation {
		return ExitUsage, usagef("run %s changed while this resume waited (now %s); look at lath runs, then resume again if needed", id, now.Status)
	}
	if err := e.refuseOlder(ctx, store, now, "resume", older); err != nil {
		return openCode(err), err
	}
	return e.applyOn(ctx, store, f, in, id, from, false)
}

func callKeys(v journal.View) []string {
	var keys []string
	for _, r := range v.Records {
		if r.Kind != journal.KindSignal {
			keys = append(keys, r.Key)
		}
	}
	return keys
}

// previewResume is `resume --dry-run`: what a resume would do, changing
// nothing.
func (e *env) previewResume(ctx context.Context, store *filestore.Store, v journal.View, from string) (int, error) {
	if from == "" {
		_, _ = fmt.Fprintf(e.errw, "run %s (%s) would continue as it stands; %s\n", v.Run, v.Status, noteOf(v))
		return ExitOK, nil
	}
	p, err := journal.PlanReset(v, journal.ResetRequest{From: from}, func(id journal.RunID) (journal.View, error) { return store.View(ctx, id) })
	if err != nil {
		return ExitUsage, err
	}
	_, _ = fmt.Fprintf(e.out, "run %s would start attempt %d from %s\n", v.Run, p.Attempt, p.From)
	if p.Why != "" {
		_, _ = fmt.Fprintf(e.out, "  moved from %s: %s\n", p.Requested, p.Why)
	}
	if len(p.Kept) > 0 {
		_, _ = fmt.Fprintf(e.out, "kept, not done again: %s\n", strings.Join(p.Kept, ", "))
	}
	if len(p.Again) > 0 {
		_, _ = fmt.Fprintln(e.out, "done again:")
		for _, c := range p.Again {
			line := "  " + c.Key
			if c.Action != "" {
				line += " (" + c.Action + ")"
			}
			if c.Unknown {
				line += "  may already have happened"
			}
			_, _ = fmt.Fprintln(e.out, line)
		}
	}
	for _, n := range p.Notes {
		_, _ = fmt.Fprintln(e.out, "note:", n)
	}
	for _, u := range p.Unknown {
		_, _ = fmt.Fprintln(e.out, "unknown outcome:", u)
	}
	return ExitOK, nil
}

// sendVerb is `send <run> <signal> <value> [--no-resume]`: it keeps the
// signal in the run's inbox, then continues the run unless told not to.
func (e *env) sendVerb(ctx context.Context, args []string) (int, error) {
	if err := refuseUnderMode("send"); err != nil {
		return ExitUsage, err
	}
	noResume, args, err := takeSwitch(args, noResumeFlag)
	if err != nil {
		return ExitUsage, err
	}
	older, args, err := takeSwitch(args, olderFlag)
	if err != nil {
		return ExitUsage, err
	}
	if len(args) != 3 {
		return ExitUsage, usagef("send takes a run id, a signal and a value")
	}
	id, signal, payload := workflow.RunID(args[0]), args[1], payloadOf(args[2])
	if _, ok := undoTarget(id); ok {
		return ExitUsage, usagef("%s is an undo run; it takes no signal", id)
	}
	store, err := e.storeOf(id)
	if err != nil {
		return openCode(err), err
	}
	defer func() { _ = store.Close() }()
	v, f, in, err := e.open(ctx, store, id)
	if err != nil {
		return openCode(err), err
	}
	if v.Status.Stopped() {
		return ExitUsage, usagef("run %s is %s; it takes no signal", id, v.Status)
	}
	if err := f.sealed().checkSignal(signal, payload); err != nil {
		return ExitUsage, err
	}
	if !noResume {
		// Asked before the signal is kept, so a refusal changes nothing.
		if err := e.refuseOlder(ctx, store, v, "send", older); err != nil {
			return openCode(err), err
		}
	}
	if err := store.Deliver(ctx, id, journal.Record{ID: signal, Output: payload, Codec: journal.JSONCodec, Writer: "lath send", At: e.now()}); err != nil {
		return ExitInternal, err
	}
	_, _ = fmt.Fprintf(e.errw, "sent %s to run %s\n", signal, id)
	if noResume {
		return ExitOK, nil
	}
	unlock, err := e.lock(ctx, f, in)
	if err != nil {
		return ExitInternal, fmt.Errorf("the signal is kept, but the run could not be continued: %w", err)
	}
	defer unlock()
	// Read again under the lock: the run may have ended since it was read.
	if v, err = store.View(ctx, id); err != nil {
		return ExitInternal, err
	}
	if v.Status.Stopped() {
		_, _ = fmt.Fprintf(e.errw, "run %s ended (%s) before it could take the signal; nothing more to do\n", id, v.Status)
		return ExitOK, nil
	}
	return e.applyOn(ctx, store, f, in, id, "", false)
}

// undoVerb is `undo <run> [--skip=<call>,...]`: it undoes what the run made,
// newest first, each effect by a run of its own (<run>/undo-<hash>), so an
// undo that stops halfway continues where it stopped when lath undo runs
// again, and never undoes one effect twice. It refuses, undoing
// nothing, while any effect has no undo, unless --skip names it.
func (e *env) undoVerb(ctx context.Context, args []string) (int, error) {
	if err := refuseUnderMode("undo"); err != nil {
		return ExitUsage, err
	}
	older, args, err := takeSwitch(args, olderFlag)
	if err != nil {
		return ExitUsage, err
	}
	values, hasSkip, args := takeFlags(args, skipFlag)
	if hasSkip && len(values) == 0 {
		return ExitUsage, usagef("--skip needs =<call>[,<call>...]")
	}
	var skips []string
	for _, v := range values {
		if v == "" {
			return ExitUsage, usagef("--skip needs =<call>[,<call>...]")
		}
		skips = append(skips, strings.Split(v, ",")...)
	}
	if len(args) != 1 {
		return ExitUsage, usagef("undo takes one run id")
	}
	id := workflow.RunID(args[0])
	if target, ok := undoTarget(id); ok {
		return ExitUsage, usagef("%s is an undo run; to carry it on, undo the run it belongs to: lath undo %s", id, target)
	}
	store, err := e.storeOf(id)
	if err != nil {
		return openCode(err), err
	}
	defer func() { _ = store.Close() }()
	// Undo needs only the saved calls and the undo actions, so a run whose
	// flow was renamed, removed or changed its input can still be undone.
	// Only the lock needs the flow: without it, the runs folder's lock is
	// taken, which does not hold off a run of the flow on another machine.
	var flow string
	v, f, in, err := e.open(ctx, store, id)
	switch {
	case err == nil:
		flow = f.Name()
	case errors.Is(err, ErrUsage) && v.Flow != "":
		flow, in = v.Flow, nil
		_, _ = fmt.Fprintf(e.errw, "note: %v; undoing it from its saved calls under this folder's lock only, so make sure no run of %s is under way on another machine\n", err, v.Flow)
	default:
		return openCode(err), err
	}
	actions, err := undoActions(e.cfg.Undo)
	if err != nil {
		return ExitUsage, err
	}
	unlock, err := e.lockFlow(ctx, flow, in)
	if err != nil {
		return ExitInternal, err
	}
	defer unlock()
	// Read again under the lock: a run that has not stopped may still make
	// changes, so undoing it now could miss them. undo.Run refuses it too;
	// asked here first so the person is told what to do about it.
	if v, err = store.View(ctx, id); err != nil {
		return ExitInternal, err
	}
	if !v.Status.Stopped() {
		return ExitUsage, usagef("run %s is %s, so it may still change things; finish it first (%s), then undo it",
			id, v.Status, finishHint(v))
	}
	// A later run of the same flow may use what this one made (it found the
	// release running, or rewrote the site file), so undoing an older run
	// could take the live one down. The person decides, with --older.
	if !older {
		later, err := laterRuns(ctx, store, v)
		if err != nil {
			return ExitInternal, err
		}
		if len(later) > 0 {
			return ExitUsage, usagef("run %s is not the newest %s run (later: %s); what it made may now serve them. Undo the later runs first, then pass --older; or check by hand and pass --older",
				id, v.Flow, strings.Join(later, ", "))
		}
	}
	for _, r := range v.Records {
		if r.Action == docker.StopPrevious.Name() && slices.Contains(skips, r.Key) {
			_, _ = fmt.Fprintf(e.errw, "note: %s already removed the old release; undoing what replaced it leaves nothing serving until you deploy the old release again\n", r.Key)
			break
		}
	}
	_, _ = fmt.Fprintf(e.errw, "undoing run %s, newest first\n", id)
	res, err := undo.Run(withLog(ctx, e), store, id, actions, undo.Skip(skips...))
	for _, k := range res.Undone {
		_, _ = fmt.Fprintf(e.errw, "  undone %s\n", k)
	}
	if err != nil {
		if ctx.Err() != nil {
			// Stopped by the person; what was undone is listed above, and
			// lath undo carries on from there.
			_, _ = fmt.Fprintf(e.errw, "undo stopped; carry it on with: lath undo %s\n", id)
			return ExitStopped, nil
		}
		if errors.Is(err, undo.ErrNotCovered) {
			_, _ = fmt.Fprintln(e.errw, "nothing was undone; for each call listed, look at what it left (a call a crash cut off may have made something) and undo that by hand, then name the call with --skip=<call>; or give its action an undo")
			return ExitFailed, err
		}
		if errors.Is(err, workflow.ErrMisuse) {
			return ExitUsage, err
		}
		var re *workflow.RunError
		if errors.As(err, &re) {
			_, _ = fmt.Fprintf(e.errw, "the undo stopped; after fixing the cause run it again: lath undo %s\n", id)
			return ExitFailed, err
		}
		return ExitInternal, err
	}
	_, _ = fmt.Fprintf(e.errw, "run %s: undone (%d)\n", id, len(res.Undone))
	return ExitOK, nil
}

// refuseOlder refuses to carry on a run that is not the newest of its flow
// unless --older: going on could route traffic back to what it made and stop
// what a later run deployed.
func (e *env) refuseOlder(ctx context.Context, store *filestore.Store, v journal.View, verb string, older bool) error {
	if older {
		return nil
	}
	later, err := laterRuns(ctx, store, v)
	if err != nil {
		return err
	}
	if len(later) > 0 {
		return usagef("run %s is not the newest %s run (later: %s); carrying it on could take over from them. Check by hand, then pass --older to %s it",
			v.Run, v.Flow, strings.Join(later, ", "), verb)
	}
	return nil
}

// laterRuns lists the runs of v's flow started after v that made something
// (a call that is not read-only). Whether they were undone since is not
// known here, so the person checks and passes --older.
func laterRuns(ctx context.Context, store *filestore.Store, v journal.View) ([]string, error) {
	ids, err := store.Runs()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		if _, ok := undoTarget(id); ok || id == v.Run {
			continue
		}
		o, err := store.View(ctx, id)
		if err != nil {
			continue // runs reports it; a damaged run blocks nothing here
		}
		if o.Flow != v.Flow || !o.Created.After(v.Created) {
			continue
		}
		for _, r := range o.Records {
			if r.Kind == journal.KindDo && !r.ReadOnly {
				out = append(out, string(o.Run))
				break
			}
		}
	}
	return out, nil
}

// undoActions is Builtins plus the definition's own, refusing two with one
// name: undo.Run could not tell which of them undoes a call.
func undoActions(own []undo.Action) ([]undo.Action, error) {
	out := Builtins()
	seen := map[string]bool{}
	for _, a := range out {
		seen[a.Name()] = true
	}
	mine := map[string]bool{}
	for _, a := range own {
		if a == nil {
			continue
		}
		name := a.Name()
		switch {
		case mine[name]:
			return nil, usagef("UndoActions lists %q twice; keep one", name)
		case seen[name]:
			return nil, usagef("UndoActions lists %q, which lath already undoes itself; remove it from UndoActions", name)
		}
		mine[name], seen[name] = true, true
		out = append(out, a)
	}
	return out, nil
}

// undoRunName matches the run id undo.Run gives the run that undoes one
// effect: the id of the run that made it, "/undo-" and 16 hex digits, or "undo-" and 32 when that is too long.
var undoRunName = regexp.MustCompile(`^(?:(.+)/)?undo-([0-9a-f]{16}|[0-9a-f]{32})$`)

// undoTarget reports whether id is an undo run, and the run it undoes when
// the id names it.
func undoTarget(id workflow.RunID) (string, bool) {
	m := undoRunName.FindStringSubmatch(string(id))
	if m == nil || (m[1] == "") != (len(m[2]) == 32) {
		return "", false
	}
	if m[1] == "" {
		return "<run>", true
	}
	return m[1], true
}

// finishHint says how a run that has not stopped gets to stop.
func finishHint(v journal.View) string {
	if v.Status == journal.RunWaiting && len(v.Waits) > 0 && v.Waits[0].Signal != "" {
		return fmt.Sprintf("answer it with lath send %s %s <value>, or lath resume %s", v.Run, v.Waits[0].Signal, v.Run)
	}
	return fmt.Sprintf("lath resume %s; if it is still running elsewhere, wait for it", v.Run)
}

// Builtins are the undo actions of lath's own actions, which undo always
// knows.
func Builtins() []undo.Action {
	var out []undo.Action
	add := func(a undo.Action, ok bool) {
		if ok {
			out = append(out, a)
		}
	}
	add(undo.Undoable[docker.BuildInput, docker.Built](docker.Build))
	add(undo.Undoable[docker.StartInput, docker.App](docker.Start))
	add(undo.Undoable[docker.HealthInput, docker.App](docker.WaitHealthy))
	add(undo.Undoable[caddy.RouteInput, caddy.Routed](caddy.Route))
	return out
}

// storeOf opens the store for a verb on a saved run. With no runs folder yet
// there is no such run, and nothing is created to say so: resume --dry-run,
// send and undo write nothing for a run that does not exist.
func (e *env) storeOf(id workflow.RunID) (*filestore.Store, error) {
	if _, err := os.Stat(e.dir); errors.Is(err, os.ErrNotExist) {
		return nil, usagef("no run %s in %s (lath runs lists them)", id, e.dir)
	}
	return filestore.Dir(e.dir), nil
}
