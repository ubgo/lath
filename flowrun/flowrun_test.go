package flowrun

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"github.com/ubgo/lath/kit/lock"
	"github.com/ubgo/lath/kit/runner"
	"github.com/ubgo/lath/kit/ssh"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ubgo/lath/action"
	"github.com/ubgo/lath/actions/docker"
	workflow "github.com/ubgo/workflow"
	"github.com/ubgo/workflow/filestore"
	"github.com/ubgo/workflow/journal"
	"github.com/ubgo/workflow/undo"
)

// world is what the test actions touch: counters and a switch that makes
// one of them fail.
type world struct {
	made    atomic.Int32 // real runs of "make"
	shipped atomic.Int32
	undone  []string
	breakIt atomic.Bool
}

type shipIn struct {
	Env   string `json:"env"`
	Count int    `json:"count"`
}

func (w *world) actions() (action.Action[string, string], action.Action[string, string], action.Action[string, string]) {
	mk := action.New("t.make", func(ctx context.Context, s string) (string, error) {
		w.made.Add(1)
		return "made-" + s, nil
	}).WithDryRun(func(ctx context.Context, s string) (string, error) {
		action.Logf(ctx, "would make %s", s)
		return "made-" + s, nil
	}).WithUndo(func(ctx context.Context, in, out string) error {
		w.undone = append(w.undone, "make:"+out)
		return nil
	})
	ship := action.New("t.ship", func(ctx context.Context, s string) (string, error) {
		if w.breakIt.Load() {
			return "", workflow.Permanent(errors.New("the target is down"))
		}
		w.shipped.Add(1)
		return "shipped-" + s, nil
	}).WithDryRun(func(ctx context.Context, s string) (string, error) {
		action.Logf(ctx, "would ship %s", s)
		return "shipped-" + s, nil
	}).WithUndo(func(ctx context.Context, in, out string) error {
		w.undone = append(w.undone, "ship:"+out)
		return nil
	})
	bare := action.New("t.bare", func(ctx context.Context, s string) (string, error) { return s, nil }).
		WithDryRun(func(ctx context.Context, s string) (string, error) { return s, nil })
	return mk, ship, bare
}

var approve = workflow.NewSignal[bool]("approve")

type harness struct {
	t     *testing.T
	w     *world
	dir   string
	out   bytes.Buffer
	errw  bytes.Buffer
	stdin string
	tty   bool
	flows map[string]Flow
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, w: &world{}, dir: filepath.Join(t.TempDir(), "runs")}
	mk, ship, bare := h.w.actions()
	deploy := func(ctx workflow.Ctx, in shipIn) (string, error) {
		a, err := workflow.Do(ctx, "make", mk, in.Env)
		if err != nil {
			return "", err
		}
		b, err := workflow.Do(ctx, "ship", ship, a)
		if err != nil {
			return "", err
		}
		return b, nil
	}
	gated := func(ctx workflow.Ctx, env string) (string, error) {
		a, err := workflow.Do(ctx, "make", mk, env)
		if err != nil {
			return "", err
		}
		if err := workflow.Event(ctx, "ask", "ship "+a+"? answer with approve"); err != nil {
			return "", err
		}
		ok, err := workflow.Wait(ctx, "approve", approve)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", workflow.Permanent(errors.New("not approved"))
		}
		return workflow.Do(ctx, "ship", ship, a)
	}
	plain := func(ctx workflow.Ctx, env string) (string, error) {
		a, err := workflow.Do(ctx, "make", mk, env)
		if err != nil {
			return "", err
		}
		return workflow.Do(ctx, "bare", bare, a)
	}
	h.flows = map[string]Flow{
		"deploy": Define("deploy", deploy),
		"gated":  Of(workflow.Define("gated", gated, workflow.Accepts(approve))),
		"plain":  Define("plain", plain),
	}
	return h
}

func (h *harness) main(args ...string) int {
	h.t.Helper()
	h.out.Reset()
	h.errw.Reset()
	tty := h.tty
	code := Main(context.Background(), Config{
		Flows: h.flows, Dir: h.dir, Stdin: strings.NewReader(h.stdin), Stdout: &h.out, Stderr: &h.errw, Interactive: &tty,
	}, args)
	h.t.Logf("lath %s -> %d\n%s%s", strings.Join(args, " "), code, h.errw.String(), h.out.String())
	return code
}

// runID is the run a real run printed.
func (h *harness) runID() string {
	h.t.Helper()
	for _, line := range strings.Split(h.errw.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, "run "); ok {
			id, _, _ := strings.Cut(rest, " ")
			return strings.TrimSuffix(id, ":")
		}
	}
	h.t.Fatalf("no run id in %q", h.errw.String())
	return ""
}

func TestRehearsalWritesNothing(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if h.w.made.Load() != 0 || h.w.shipped.Load() != 0 {
		t.Fatal("a rehearsal did the real thing")
	}
	if !strings.Contains(h.errw.String(), "would make prod") || !strings.Contains(h.errw.String(), "would ship made-prod") {
		t.Fatalf("the rehearsal did not say what it would do: %q", h.errw.String())
	}
	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a rehearsal wrote the runs folder: %v", err)
	}
}

func TestApplyRunsAndKeepsHistory(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if h.w.made.Load() != 1 || h.w.shipped.Load() != 1 {
		t.Fatalf("made %d, shipped %d", h.w.made.Load(), h.w.shipped.Load())
	}
	if !strings.Contains(h.out.String(), `"shipped-made-prod"`) {
		t.Fatalf("output %q", h.out.String())
	}
	b, err := os.ReadFile(filepath.Join(h.dir, ".gitignore"))
	if err != nil || string(b) != "*\n" {
		t.Fatalf("runs folder not ignored: %q %v", b, err)
	}
	if code := h.main("runs"); code != ExitOK || !strings.Contains(h.out.String(), "deploy") || !strings.Contains(h.out.String(), "done") {
		t.Fatalf("runs listed %q", h.out.String())
	}
}

func TestResumeAFailedRunSkipsFinishedCalls(t *testing.T) {
	h := newHarness(t)
	h.w.breakIt.Store(true)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitFailed {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	if !strings.Contains(h.errw.String(), "lath resume "+id) {
		t.Fatalf("no resume hint: %q", h.errw.String())
	}
	// The preview names what runs again, and changes nothing.
	if code := h.main("resume", id, "--dry-run"); code != ExitOK || !strings.Contains(h.out.String(), "ship#0") {
		t.Fatalf("preview %d %q", code, h.out.String())
	}
	if h.w.shipped.Load() != 0 {
		t.Fatal("the preview ran a call")
	}
	h.w.breakIt.Store(false)
	if code := h.main("resume", id); code != ExitOK {
		t.Fatalf("resume exit %d", code)
	}
	if h.w.made.Load() != 1 || h.w.shipped.Load() != 1 {
		t.Fatalf("made %d (want 1: not again), shipped %d", h.w.made.Load(), h.w.shipped.Load())
	}
	// --from runs a finished call again.
	if code := h.main("resume", id, "--from=make#0"); code != ExitOK {
		t.Fatalf("resume --from exit %d", code)
	}
	if h.w.made.Load() != 2 || h.w.shipped.Load() != 2 {
		t.Fatalf("after --from: made %d, shipped %d", h.w.made.Load(), h.w.shipped.Load())
	}
}

func TestWaitingRunIsAnsweredBySend(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "gated", "prod", "--apply"); code != ExitWaiting {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	if !strings.Contains(h.errw.String(), "lath send "+id+" approve <value>") {
		t.Fatalf("no send hint: %q", h.errw.String())
	}
	if code := h.main("send", id, "approve", "nope"); code != ExitUsage {
		t.Fatalf("a payload of the wrong type was accepted: %d", code)
	}
	if code := h.main("send", id, "approve", "true"); code != ExitOK {
		t.Fatalf("send exit %d", code)
	}
	if h.w.made.Load() != 1 || h.w.shipped.Load() != 1 {
		t.Fatalf("made %d, shipped %d", h.w.made.Load(), h.w.shipped.Load())
	}
}

func TestTerminalAnswersAPrompt(t *testing.T) {
	h := newHarness(t)
	h.tty, h.stdin = true, "true\n"
	if code := h.main("run", "gated", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(h.errw.String(), "ship made-prod? answer with approve") {
		t.Fatalf("the prompt did not show the event: %q", h.errw.String())
	}
}

func TestUndoNewestFirstAndRefusesUncovered(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	cfgUndo := func(args ...string) int {
		mk, ship, _ := h.w.actions()
		h.out.Reset()
		h.errw.Reset()
		f := false
		ua, _ := undoableOf(mk)
		ub, _ := undoableOf(ship)
		code := Main(context.Background(), Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader(""), Undo: append(ua, ub...)}, args)
		t.Logf("lath %v -> %d\n%s", args, code, h.errw.String())
		return code
	}
	if code := cfgUndo("undo", id); code != ExitOK {
		t.Fatalf("undo exit %d", code)
	}
	if got := strings.Join(h.w.undone, ","); got != "ship:shipped-made-prod,make:made-prod" {
		t.Fatalf("undone in order %q", got)
	}
	// The same command again finds the finished undo run and undoes nothing
	// twice; resume of the undo run itself points at that command.
	if code := cfgUndo("undo", id); code != ExitOK || len(h.w.undone) != 2 {
		t.Fatalf("a second undo: exit %d, undone %v", code, h.w.undone)
	}
	// Another --skip list reaches the same undo runs: still nothing twice.
	if code := cfgUndo("undo", id, "--skip=ship#0"); code != ExitOK || len(h.w.undone) != 2 {
		t.Fatalf("an undo with another --skip list: exit %d, undone %v", code, h.w.undone)
	}
	if code := h.main("runs"); code != ExitOK {
		t.Fatalf("runs exit %d", code)
	}
	undoRun := regexp.MustCompile(regexp.QuoteMeta(id) + `/undo-[0-9a-f]{16}`).FindString(h.out.String())
	if undoRun == "" {
		t.Fatalf("runs did not list the undo run: %q", h.out.String())
	}
	if code := h.main("resume", undoRun); code != ExitUsage || !strings.Contains(h.errw.String(), "lath undo "+id) {
		t.Fatalf("resume of an undo run: exit %d, %q", code, h.errw.String())
	}
	// A run with an effect that has no undo is refused, and nothing undone.
	h.w.undone = nil
	if code := h.main("run", "plain", "x", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	id = h.runID()
	if code := cfgUndo("undo", id); code != ExitFailed {
		t.Fatalf("an uncovered undo exit %d", code)
	}
	if len(h.w.undone) != 0 {
		t.Fatalf("a refused undo undid %v", h.w.undone)
	}
	// --skip may come more than once; every one counts.
	if code := cfgUndo("undo", id, "--skip=bare#0", "--skip=gone#0"); code != ExitOK || strings.Join(h.w.undone, ",") != "make:made-x" {
		t.Fatalf("undo --skip: %d %v", code, h.w.undone)
	}
}

// TestUndoRefusals: undo refuses a run that has not stopped, saying how to
// finish it, and an undo list with two actions of one name, saying which;
// neither undoes anything.
func TestUndoRefusals(t *testing.T) {
	h := newHarness(t)
	mk, _, _ := h.w.actions()
	ua, _ := undoableOf(mk)
	undoWith := func(own []undo.Action, args ...string) int {
		h.out.Reset()
		h.errw.Reset()
		f := false
		code := Main(context.Background(), Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader(""), Undo: own}, args)
		t.Logf("lath %v -> %d\n%s", args, code, h.errw.String())
		return code
	}
	if code := h.main("run", "gated", "prod", "--apply"); code != ExitWaiting {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	if code := undoWith(ua, "undo", id); code != ExitUsage ||
		!strings.Contains(h.errw.String(), "is waiting") || !strings.Contains(h.errw.String(), "lath send "+id+" approve") {
		t.Fatalf("undo of a waiting run: exit %d, %q", code, h.errw.String())
	}
	if code := h.main("send", id, "approve", "true"); code != ExitOK {
		t.Fatalf("send exit %d", code)
	}
	if code := undoWith(append(ua, ua...), "undo", id); code != ExitUsage || !strings.Contains(h.errw.String(), "twice") {
		t.Fatalf("two undo actions of one name: exit %d, %q", code, h.errw.String())
	}
	if code := undoWith(append(ua, Builtins()[0]), "undo", id); code != ExitUsage || !strings.Contains(h.errw.String(), "already undoes itself") {
		t.Fatalf("an undo action lath already has: exit %d, %q", code, h.errw.String())
	}
	if len(h.w.undone) != 0 {
		t.Fatalf("a refused undo undid %v", h.w.undone)
	}
	if code := undoWith(ua, "undo", id); code != ExitFailed { // ship has no undo
		t.Fatalf("exit %d", code)
	}
}

func TestSecondApplyIsLockedOut(t *testing.T) {
	h := newHarness(t)
	f := h.flows["deploy"]
	e, err := newEnv(Config{Flows: h.flows, Dir: h.dir, Stderr: &h.errw})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := e.lock(context.Background(), f, shipIn{})
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitInternal || !strings.Contains(h.errw.String(), "holds") {
		t.Fatalf("a second run was let in: %d", code)
	}
	if h.w.made.Load() != 0 {
		t.Fatal("the locked-out run did something")
	}
}

func TestTUIStopsAndTheRunResumes(t *testing.T) {
	h := newHarness(t)
	h.tty, h.stdin = true, "\nq\n"
	if code := h.main("tui", "deploy", "prod", "--apply"); code != ExitStopped {
		t.Fatalf("q exit %d, want %d", code, ExitStopped)
	}
	if h.w.made.Load() != 1 || h.w.shipped.Load() != 0 {
		t.Fatalf("after one step and q: made %d, shipped %d", h.w.made.Load(), h.w.shipped.Load())
	}
	id := h.runID()
	// The call that was declined is not saved as started: nothing is unknown.
	if v, err := filestore.Dir(h.dir).View(context.Background(), workflow.RunID(id)); err != nil || len(v.Records) != 1 || v.Records[0].Status != journal.StatusDone {
		t.Fatalf("after q the run holds %+v, %v; want the call that ran alone", v.Records, err)
	}
	h.tty, h.stdin = false, ""
	if code := h.main("resume", id); code != ExitOK {
		t.Fatalf("resume exit %d", code)
	}
	if h.w.made.Load() != 1 || h.w.shipped.Load() != 1 {
		t.Fatalf("after resume: made %d, shipped %d", h.w.made.Load(), h.w.shipped.Load())
	}
}

func TestModeEnvForcesARehearsal(t *testing.T) {
	t.Setenv(ModeEnv, "dry-run")
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if h.w.made.Load() != 0 {
		t.Fatal("--apply ran for real under LATH_MODE")
	}
}

func TestRunIDsSortByTime(t *testing.T) {
	e := &env{now: func() time.Time { return time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC) }}
	id := e.newRunID("ops release")
	if !strings.HasPrefix(id, "ops.release-20261228-100000-") || len(id) != len("ops.release-20261228-100000-")+6 {
		t.Fatalf("id %q", id)
	}
}

func TestUnknownRunAndFlow(t *testing.T) {
	h := newHarness(t)
	if code := h.main("resume", "nope"); code != ExitUsage {
		t.Fatalf("resume of no run: %d", code)
	}
	if code := h.main("run", "nope"); code != ExitUsage {
		t.Fatalf("run of no flow: %d", code)
	}
}

// TestSwitchesTakeNoValue: --apply=false is refused rather than read as
// --apply, and the runs folder a first apply makes (the lock is taken in it
// first) is private to the user.
func TestSwitchesTakeNoValue(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{
		{"run", "deploy", "prod", "--apply=false"},
		{"resume", "x", "--dry-run=no"},
		{"send", "x", "approve", "true", "--no-resume=0"},
	} {
		if code := h.main(args...); code != ExitUsage || !strings.Contains(h.errw.String(), "takes no value") {
			t.Fatalf("%v: exit %d, %q", args, code, h.errw.String())
		}
	}
	if h.w.made.Load() != 0 {
		t.Fatalf("a refused --apply=false made %d", h.w.made.Load())
	}
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	st, err := os.Stat(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("the runs folder is %v, want private (0700)", st.Mode().Perm())
	}
	if b, err := os.ReadFile(filepath.Join(h.dir, ".gitignore")); err != nil || string(b) != "*\n" {
		t.Fatalf("the runs folder's .gitignore: %q, %v", b, err)
	}
}

// TestAnExistingRunsFolderIsLeftAsItIs: a folder LATH_RUNS names that exists
// keeps its mode and gets no .gitignore (it may be a repository's root).
func TestAnExistingRunsFolderIsLeftAsItIs(t *testing.T) {
	h := newHarness(t)
	if err := os.MkdirAll(h.dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if st, err := os.Stat(h.dir); err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("an existing folder's mode was changed: %v %v", st.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, ".gitignore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an existing folder got a .gitignore: %v", err)
	}
}

// TestRehearsalStoppedByThePerson: q or Ctrl-C during a rehearsal exits
// 130, quietly.
func TestRehearsalStoppedByThePerson(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := false
	code := Main(ctx, Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader("")}, []string{"run", "deploy", "prod"})
	if code != ExitStopped || strings.Contains(h.errw.String(), "context canceled") {
		t.Fatalf("exit %d, %q", code, h.errw.String())
	}
}

// TestOpenErrors: a run the definition no longer fits is a usage mistake;
// a store that cannot be read is lath's own failure.
func TestOpenErrors(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	delete(h.flows, "deploy")
	if code := h.main("resume", id); code != ExitUsage {
		t.Fatalf("a run of a flow that is gone: exit %d", code)
	}
	if err := os.Chmod(h.dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.dir, 0o700) })
	if os.Getuid() == 0 {
		t.Skip("root reads any folder")
	}
	if code := h.main("resume", id); code != ExitInternal {
		t.Fatalf("an unreadable store: exit %d", code)
	}
}

// TestStoppedByThePerson: a run stopped on purpose (its context cancelled,
// as q in the tui or Ctrl-C does) exits 130 with the resume hint, not as a
// fault of lath.
func TestStoppedByThePerson(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := false
	code := Main(ctx, Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader("")}, []string{"run", "deploy", "prod", "--apply"})
	if code != ExitStopped || !strings.Contains(h.errw.String(), "lath resume") || strings.Contains(h.errw.String(), "context canceled") {
		t.Fatalf("exit %d, %q", code, h.errw.String())
	}
}

// TestUndoWarnsWhenTheOldReleaseIsGone: skipping a stop-previous call is
// allowed, but undo says the site will have nothing serving.
func TestUndoWarnsWhenTheOldReleaseIsGone(t *testing.T) {
	h := newHarness(t)
	retire := action.New(docker.StopPrevious.Name(), func(context.Context, string) (string, error) { return "retired", nil }).
		WithDryRun(func(context.Context, string) (string, error) { return "would retire", nil })
	h.flows["retire"] = Define("retire", func(ctx workflow.Ctx, env string) (string, error) {
		return workflow.Do(ctx, "stop-old", retire, env)
	})
	if code := h.main("run", "retire", "x", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	if code := h.main("undo", id, "--skip=stop-old#0"); code != ExitOK || !strings.Contains(h.errw.String(), "nothing serving") {
		t.Fatalf("exit %d, %q", code, h.errw.String())
	}
}

// TestRunsByTypedName: `lath runs ops release` finds the runs of the flow
// saved as ops.release, and leaves out the others.
func TestRunsByTypedName(t *testing.T) {
	h := newHarness(t)
	h.flows["ops release"] = Define("ops.release", func(ctx workflow.Ctx, env string) (string, error) { return env, nil })
	if code := h.main("run", "ops release", "x", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	h.flows["ops check"] = Define("ops.check", func(ctx workflow.Ctx, env string) (string, error) { return env, nil })
	if code := h.main("run", "ops check", "x", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if code := h.main("runs", "ops", "release"); code != ExitOK || !strings.Contains(h.out.String(), "ops.release") || strings.Contains(h.out.String(), "ops.check") {
		t.Fatalf("exit %d, %q", code, h.out.String())
	}
}

func TestRunsListsTheRestWhenOneIsDamaged(t *testing.T) {
	h := newHarness(t)
	for _, env := range []string{"a", "b"} {
		if code := h.main("run", "deploy", env, "--apply"); code != ExitOK {
			t.Fatalf("exit %d", code)
		}
	}
	ids, err := os.ReadDir(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for _, d := range ids {
		if d.IsDir() {
			runs = append(runs, d.Name())
		}
	}
	slices.Sort(runs)
	if len(runs) != 2 {
		t.Fatalf("runs on disk %v", runs)
	}
	recs, err := os.ReadDir(filepath.Join(h.dir, runs[0], "records"))
	if err != nil || len(recs) == 0 {
		t.Fatalf("records %v, %v", recs, err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, runs[0], "records", recs[0].Name()), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	code := h.main("runs")
	if code != ExitInternal || !strings.Contains(h.out.String(), runs[1]) || !strings.Contains(h.errw.String(), runs[0]) {
		t.Fatalf("exit %d, out %q, err %q", code, h.out.String(), h.errw.String())
	}
}

// A later run of the flow may serve from what an older one made: undo of the
// older run is refused until --older says the person checked.
func TestUndoOfAnOlderRunNeedsOlder(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	first := h.runID()
	time.Sleep(10 * time.Millisecond) // Created orders the runs
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	second := h.runID()
	mk, ship, _ := h.w.actions()
	ua, _ := undoableOf(mk)
	ub, _ := undoableOf(ship)
	undo := func(args ...string) int {
		h.out.Reset()
		h.errw.Reset()
		f := false
		return Main(context.Background(), Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader(""), Undo: append(ua, ub...)}, args)
	}
	if code := undo("undo", first); code != ExitUsage || !strings.Contains(h.errw.String(), second) || !strings.Contains(h.errw.String(), "--older") || len(h.w.undone) != 0 {
		t.Fatalf("undo of the older run: exit %d, undone %v, %q", code, h.w.undone, h.errw.String())
	}
	if code := undo("undo", first, "--older"); code != ExitOK || len(h.w.undone) != 2 {
		t.Fatalf("undo --older: exit %d, undone %v, %q", code, h.w.undone, h.errw.String())
	}
	if code := undo("undo", second); code != ExitOK {
		t.Fatalf("undo of the newest run: exit %d, %q", code, h.errw.String())
	}
}

func TestRunWithAnIDTakenByAnotherInputIsAUsageError(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply", "--run=r1"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	for _, env := range []string{"staging", "prod"} {
		if code := h.main("run", "deploy", env, "--apply", "--run=r1"); code != ExitUsage || !strings.Contains(h.errw.String(), "lath resume r1") || h.w.made.Load() != 1 {
			t.Fatalf("%s: exit %d, %q", env, code, h.errw.String())
		}
	}
}

// A --from that names no call is a usage mistake (2), as in the dry run.
func TestResumeFromAnUnknownCallIsAUsageError(t *testing.T) {
	h := newHarness(t)
	h.w.breakIt.Store(true)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitFailed {
		t.Fatalf("exit %d", code)
	}
	if code := h.main("resume", h.runID(), "--from=nope#0"); code != ExitUsage {
		t.Fatalf("exit %d, %q", code, h.errw.String())
	}
}

// Calls in workflow.Go branches reach the tui's stepper from several
// goroutines: each is asked once, one prompt at a time (run with -race).
func TestTUIStepsParallelBranches(t *testing.T) {
	h := newHarness(t)
	mk, _, _ := h.w.actions()
	h.flows["fan"] = Define("fan", func(ctx workflow.Ctx, env string) (string, error) {
		a := workflow.Go(ctx, func(ctx workflow.Ctx) (string, error) { return workflow.Do(ctx, "a", mk, env+"-a") })
		b := workflow.Go(ctx, func(ctx workflow.Ctx) (string, error) { return workflow.Do(ctx, "b", mk, env+"-b") })
		x, err := a.Get(ctx)
		if err != nil {
			return "", err
		}
		y, err := b.Get(ctx)
		return x + "," + y, err
	})
	h.tty, h.stdin = true, "\n\n"
	if code := h.main("tui", "fan", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d: %q", code, h.errw.String())
	}
	if n := strings.Count(h.errw.String(), "next: "); n != 2 || h.w.made.Load() != 2 {
		t.Fatalf("prompts %d, made %d: %q", n, h.w.made.Load(), h.errw.String())
	}
}

func TestUndoRunsAreNamedForUndoAndSend(t *testing.T) {
	h := newHarness(t)
	undoRun := "deploy-20261228-100000-abcdef/undo-0123456789abcdef"
	if code := h.main("undo", undoRun); code != ExitUsage || !strings.Contains(h.errw.String(), "lath undo deploy-20261228-100000-abcdef") {
		t.Fatalf("undo of an undo run: exit %d, %q", code, h.errw.String())
	}
	if code := h.main("send", undoRun, "go", "1"); code != ExitUsage || !strings.Contains(h.errw.String(), "takes no signal") {
		t.Fatalf("send to an undo run: exit %d, %q", code, h.errw.String())
	}
}

func TestRunsByFlowNameIsNotAPrefixMatch(t *testing.T) {
	h := newHarness(t)
	h.flows["deploy2"] = Define("deploy2", func(ctx workflow.Ctx, env string) (string, error) { return env, nil })
	if code := h.main("run", "deploy2", "x", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if code := h.main("runs", "deploy"); code != ExitOK || strings.Contains(h.out.String(), "deploy2") {
		t.Fatalf("exit %d, %q", code, h.out.String())
	}
}

// A call that failed for certain made nothing: undo of the failed run undoes
// the rest and does not stop at it.
func TestUndoAfterADefiniteFailure(t *testing.T) {
	h := newHarness(t)
	h.w.breakIt.Store(true)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitFailed {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	mk, ship, _ := h.w.actions()
	ua, _ := undoableOf(mk)
	ub, _ := undoableOf(ship)
	h.out.Reset()
	h.errw.Reset()
	f := false
	code := Main(context.Background(), Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader(""), Undo: append(ua, ub...)}, []string{"undo", id})
	if code != ExitOK || strings.Join(h.w.undone, ",") != "make:made-prod" {
		t.Fatalf("exit %d, undone %v, %q", code, h.w.undone, h.errw.String())
	}
}

func TestVerbsOnAnUnknownRunWriteNothing(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{{"resume", "nope", "--dry-run"}, {"undo", "nope"}, {"send", "nope", "go", "1"}} {
		if code := h.main(args...); code != ExitUsage || !strings.Contains(h.errw.String(), "no run nope") {
			t.Fatalf("%v: exit %d, %q", args, code, h.errw.String())
		}
	}
	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the runs folder was made: %v", err)
	}
	if code := h.main("run", "deploy", "prod", "--run"); code != ExitUsage {
		t.Fatalf("a bare --run in a rehearsal: exit %d", code)
	}
}

// A flow whose name starts with another flow name and a dash is not listed
// under the shorter name.
func TestRunsByFlowNameSkipsADashedLongerName(t *testing.T) {
	h := newHarness(t)
	h.flows["deploy-api"] = Define("deploy-api", func(ctx workflow.Ctx, env string) (string, error) { return env, nil })
	if code := h.main("run", "deploy-api", "x", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if code := h.main("runs", "deploy"); code != ExitOK || strings.Contains(h.out.String(), "deploy-api") {
		t.Fatalf("exit %d, %q", code, h.out.String())
	}
}

func TestUndoBareSkipIsAUsageError(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if code := h.main("undo", h.runID(), "--skip"); code != ExitUsage {
		t.Fatalf("bare --skip: exit %d", code)
	}
}

// Ctrl-C during an undo exits 130, as a shell reports it, and says how to
// carry on.
func TestUndoStoppedByThePersonExits130(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := action.New("t.ship", func(ctx context.Context, s string) (string, error) { return s, nil }).
		WithUndo(func(ctx context.Context, in, out string) error {
			cancel()
			return ctx.Err()
		})
	mk, _, _ := h.w.actions()
	ua, _ := undoableOf(mk)
	us, _ := undoableOf(stop)
	h.out.Reset()
	h.errw.Reset()
	f := false
	code := Main(ctx, Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader(""), Undo: append(ua, us...)}, []string{"undo", id})
	if code != ExitStopped || !strings.Contains(h.errw.String(), "lath undo "+id) {
		t.Fatalf("exit %d, %q", code, h.errw.String())
	}
}

// A run whose flow is gone from the definition is still undone from its
// saved calls, under the runs folder's lock, with a note.
func TestUndoOfARunWhoseFlowIsGone(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	delete(h.flows, "deploy")
	mk, ship, _ := h.w.actions()
	ua, _ := undoableOf(mk)
	ub, _ := undoableOf(ship)
	h.out.Reset()
	h.errw.Reset()
	f := false
	code := Main(context.Background(), Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &f, Stdin: strings.NewReader(""), Undo: append(ua, ub...)}, []string{"undo", id})
	if code != ExitOK || strings.Join(h.w.undone, ",") != "ship:shipped-made-prod,make:made-prod" || !strings.Contains(h.errw.String(), "lock only") {
		t.Fatalf("exit %d, undone %v, %q", code, h.w.undone, h.errw.String())
	}
}

// A lock that cannot be taken (here: a runs folder lath may not write) is
// told apart from one another run holds.
func TestALockThatFailsIsNotCalledHeld(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	h := newHarness(t)
	if err := os.MkdirAll(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.dir, 0o700) })
	e, err := newEnv(Config{Flows: h.flows, Dir: h.dir, Stderr: &h.errw})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.lock(context.Background(), h.flows["deploy"], shipIn{})
	if err == nil || !strings.Contains(err.Error(), "could not take the lock") || strings.Contains(err.Error(), "holds") {
		t.Fatalf("err = %v", err)
	}
}

// Ctrl-C while the tui waits at a prompt stops lath at once with 130; it does
// not wait for Enter, and the call it asked about does not run.
func TestCtrlCAtAPromptStopsAtOnce(t *testing.T) {
	h := newHarness(t)
	pr, pw := io.Pipe() // stdin that never answers
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	tty := true
	done := make(chan int, 1)
	go func() {
		done <- Main(ctx, Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &tty, Stdin: pr}, []string{"tui", "deploy", "prod", "--apply"})
	}()
	select {
	case code := <-done:
		if code != ExitStopped || h.w.made.Load() != 0 {
			t.Fatalf("exit %d, made %d", code, h.w.made.Load())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Ctrl-C at a prompt did not stop lath")
	}
}

// A namespaced flow made with workflow.Define keeps its own name; runs finds
// it by the command that runs it.
func TestRunsByCommandOfADefinedFlow(t *testing.T) {
	h := newHarness(t)
	h.flows["ops release"] = Define("release", func(ctx workflow.Ctx, env string) (string, error) { return env, nil })
	if code := h.main("run", "ops release", "x", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if code := h.main("runs", "ops", "release"); code != ExitOK || !strings.Contains(h.out.String(), "release") {
		t.Fatalf("exit %d, %q", code, h.out.String())
	}
}

// cancelAfter runs lath with a stdin that never answers until feed, and a
// Ctrl-C after d.
func (h *harness) cancelAfter(d time.Duration, feed string, args ...string) int {
	h.t.Helper()
	pr, pw := io.Pipe()
	go func() { _, _ = io.WriteString(pw, feed) }()
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(d, cancel)
	tty := true
	done := make(chan int, 1)
	go func() {
		done <- Main(ctx, Config{Flows: h.flows, Dir: h.dir, Stdout: &h.out, Stderr: &h.errw, Interactive: &tty, Stdin: pr}, args)
	}()
	select {
	case code := <-done:
		return code
	case <-time.After(10 * time.Second):
		h.t.Fatal("Ctrl-C did not stop lath")
		return 0
	}
}

// Ctrl-C at a signal prompt stops the run (130), it does not leave it
// waiting (5) or call a rehearsal done (0).
func TestCtrlCAtASignalPromptExits130(t *testing.T) {
	for _, args := range [][]string{{"run", "gated", "prod", "--apply"}, {"run", "gated", "prod"}} {
		h := newHarness(t)
		if code := h.cancelAfter(300*time.Millisecond, "", args...); code != ExitStopped || h.w.shipped.Load() != 0 {
			t.Fatalf("%v: exit %d, shipped %d", args, code, h.w.shipped.Load())
		}
	}
}

// Ctrl-C at the tui's "run a call again?" prompt after the run exits 130.
func TestCtrlCAtTheReplayPromptExits130(t *testing.T) {
	h := newHarness(t)
	if code := h.cancelAfter(500*time.Millisecond, "c\n", "tui", "deploy", "prod", "--apply"); code != ExitStopped || h.w.shipped.Load() != 1 {
		t.Fatalf("exit %d, shipped %d", code, h.w.shipped.Load())
	}
}

// LATH_MODE asks for a rehearsal: verbs that change things are refused.
func TestModeEnvRefusesVerbsThatChangeThings(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "gated", "prod", "--apply"); code != ExitWaiting {
		t.Fatalf("exit %d", code)
	}
	id := h.runID()
	t.Setenv(ModeEnv, "dry-run")
	for _, args := range [][]string{{"resume", id}, {"send", id, "approve", "true"}, {"undo", id}} {
		if code := h.main(args...); code != ExitUsage || !strings.Contains(h.errw.String(), ModeEnv) {
			t.Fatalf("%v: exit %d", args, code)
		}
	}
	if code := h.main("resume", id, "--dry-run"); code != ExitOK {
		t.Fatalf("resume --dry-run: exit %d", code)
	}
	if h.w.shipped.Load() != 0 {
		t.Fatal("a verb changed things under LATH_MODE")
	}
}

// lockedIn names its machine: this one, with the lock at Path.
type lockedIn struct {
	Env  string `json:"env"`
	Path string `json:"path"`
}

func (l lockedIn) LockOn() (ssh.Host, string) { return ssh.Host{}, l.Path }

// A Target's lock is taken where it says: a second run while another holds
// it is refused, and a Target with no lock path is refused.
func TestTargetLockIsTakenOnItsMachine(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is not installed")
	}
	h := newHarness(t)
	mk, _, _ := h.w.actions()
	h.flows["remote"] = Define("remote", func(ctx workflow.Ctx, in lockedIn) (string, error) {
		return workflow.Do(ctx, "make", mk, in.Env)
	})
	path := filepath.Join(t.TempDir(), "deploy.lock")
	held, err := lock.AcquireOn(context.Background(), runner.Local{}, path, lock.Note("test"))
	if err != nil {
		t.Fatal(err)
	}
	in := `--input={"env":"prod","path":"` + path + `"}`
	if code := h.main("run", "remote", in, "--apply"); code != ExitInternal || !strings.Contains(h.errw.String(), "holds") || h.w.made.Load() != 0 {
		t.Fatalf("run while the Target lock is held: exit %d, made %d", code, h.w.made.Load())
	}
	_ = held.Release()
	if code := h.main("run", "remote", in, "--apply"); code != ExitOK || h.w.made.Load() != 1 {
		t.Fatalf("run once the lock is free: exit %d", code)
	}
	if code := h.main("run", "remote", `--input={"env":"prod"}`, "--apply"); code != ExitInternal || !strings.Contains(h.errw.String(), "no lock path") {
		t.Fatalf("a Target with no lock path: exit %d", code)
	}
}

// A rehearsal that reaches a wait stops there and counts as done.
func TestRehearsalStopsAtAWait(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "gated", "prod"); code != ExitOK || !strings.Contains(h.errw.String(), "a real run would wait") || h.w.made.Load() != 0 {
		t.Fatalf("exit %d, %q", code, h.errw.String())
	}
}

// q at a signal prompt stops the run (130), it does not send "q"; "q" in
// quotes does.
func TestQAtASignalPromptStops(t *testing.T) {
	h := newHarness(t)
	h.tty, h.stdin = true, "q\n"
	if code := h.main("run", "gated", "prod", "--apply"); code != ExitStopped || h.w.shipped.Load() != 0 {
		t.Fatalf("exit %d, shipped %d", code, h.w.shipped.Load())
	}
}

// At the replay prompt an unknown call is asked again, and q quits.
func TestReplayPromptAsksAgainAndQQuits(t *testing.T) {
	h := newHarness(t)
	h.tty, h.stdin = true, "c\nnope\nq\n"
	if code := h.main("tui", "deploy", "prod", "--apply"); code != ExitOK || !strings.Contains(h.errw.String(), `no call "nope"`) || strings.Contains(h.errw.String(), `no call "q"`) || h.w.shipped.Load() != 1 {
		t.Fatalf("exit %d, %q", code, h.errw.String())
	}
}

// /dev/null is a character device, but nobody types there.
func TestDevNullIsNotATerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	e, err := newEnv(Config{Flows: map[string]Flow{}, Dir: t.TempDir(), Stdin: f, Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if e.tty {
		t.Fatal("/dev/null was taken for a person at a terminal")
	}
}

// resume and send refuse a run that is not the newest of its flow unless
// --older: carrying it on could take over from the later run.
func TestResumeAndSendOfAnOlderRunNeedOlder(t *testing.T) {
	h := newHarness(t)
	if code := h.main("run", "gated", "prod", "--apply"); code != ExitWaiting {
		t.Fatalf("exit %d", code)
	}
	first := h.runID()
	time.Sleep(10 * time.Millisecond) // Created orders the runs
	if code := h.main("run", "deploy", "prod", "--apply"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	if code := h.main("run", "gated", "prod", "--apply"); code != ExitWaiting {
		t.Fatalf("exit %d", code)
	}
	shipped := h.w.shipped.Load()
	for _, args := range [][]string{{"resume", first}, {"send", first, "approve", "true"}} {
		if code := h.main(args...); code != ExitUsage || !strings.Contains(h.errw.String(), "--older") {
			t.Fatalf("%v: exit %d, %q", args, code, h.errw.String())
		}
	}
	v, err := filestore.Dir(h.dir).View(context.Background(), workflow.RunID(first))
	if err != nil || slices.ContainsFunc(v.Records, func(r journal.Record) bool { return r.Kind == journal.KindSignal }) || h.w.shipped.Load() != shipped {
		t.Fatalf("a refused send changed things: %v", err)
	}
	if code := h.main("send", first, "approve", "true", "--older"); code != ExitOK || h.w.shipped.Load() != shipped+1 {
		t.Fatalf("send --older: exit %d, %q", code, h.errw.String())
	}
}

// At the step prompt only enter, c and q are answers: anything else runs
// nothing and asks again.
func TestStepPromptAsksAgainOnAnythingElse(t *testing.T) {
	h := newHarness(t)
	h.tty, h.stdin = true, "n\nstop\nQ\n"
	if code := h.main("tui", "deploy", "prod", "--apply"); code != ExitStopped || h.w.made.Load() != 0 || !strings.Contains(h.errw.String(), `"n" is not an answer`) {
		t.Fatalf("exit %d, made %d, %q", code, h.w.made.Load(), h.errw.String())
	}
}

// A call whose own context ends while the prompt asks about it (its time
// limit) ends as that call, not as a stop by the person.
func TestStepPromptCallEndingIsNotAStop(t *testing.T) {
	pr, pw := io.Pipe() // nobody answers
	defer func() { _ = pw.Close() }()
	e := &env{errw: io.Discard, in: bufio.NewReader(pr), stop: func() {}}
	pass, cancel := context.WithCancel(context.Background())
	defer cancel()
	step := e.stepper(pass, cancel)
	call, callCancel := context.WithTimeout(pass, 50*time.Millisecond)
	defer callCancel()
	step(call, workflow.CallInfo{Key: "x#0"})
	if call.Err() == nil || pass.Err() != nil {
		t.Fatalf("the call ended: %v, pass stopped: %v", call.Err(), pass.Err())
	}
}

// countingWriter counts prompts, safe for several goroutines.
type countingWriter struct {
	mu sync.Mutex
	n  int
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n += strings.Count(string(p), "? ")
	return len(p), nil
}

func (c *countingWriter) shown() int { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

// TestPromptsTakeTurns: two prompts at once (parallel branches) take turns;
// the second is shown only once the first has its line.
func TestPromptsTakeTurns(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	w := &countingWriter{}
	e := &env{errw: w, in: bufio.NewReader(pr), stop: func() {}}
	got := make(chan string, 2)
	for _, p := range []string{"one? ", "two? "} {
		go func() {
			s, _ := e.readLine(context.Background(), p)
			got <- s
		}()
	}
	time.Sleep(200 * time.Millisecond)
	if n := w.shown(); n != 1 {
		t.Fatalf("%d prompts shown at once", n)
	}
	_, _ = io.WriteString(pw, "a\nb\n")
	a, b := <-got, <-got
	if a+b != "ab" && a+b != "ba" || w.shown() != 2 {
		t.Fatalf("answers %q %q, prompts %d", a, b, w.shown())
	}
}

// TestTextFieldTakesBrackets: a text field takes a value that starts with [
// or { as it is typed, such as an IPv6 site.
func TestTextFieldTakesBrackets(t *testing.T) {
	h := newHarness(t)
	type siteIn struct {
		Site string `json:"site"`
	}
	var got string
	h.flows["site"] = Define("site", func(ctx workflow.Ctx, in siteIn) (string, error) { got = in.Site; return in.Site, nil })
	if code := h.main("run", "site", "--site=[::1]:443", "--apply"); code != ExitOK || got != "[::1]:443" {
		t.Fatalf("exit %d, site %q", code, got)
	}
}
