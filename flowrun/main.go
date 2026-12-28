package flowrun

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ubgo/workflow/undo"
)

// Exit codes. Failed matches lath's own code for a failed target.
const (
	ExitOK       = 0
	ExitInternal = 1 // could not run: the store, a lock, a crash of this process
	ExitUsage    = 2 // a mistake in the command line
	ExitStopped  = 130 // stopped by the person (q in the tui, Ctrl-C), as a shell reports Ctrl-C; lath resume continues it
	ExitFailed   = 4 // the run failed, changed or was cancelled
	ExitWaiting  = 5 // the run waits for a signal or a time; see the hint it prints
)

// The verbs Main takes as its first argument.
const (
	VerbRun    = "run"
	VerbRuns   = "runs"
	VerbResume = "resume"
	VerbSend   = "send"
	VerbUndo   = "undo"
	VerbTUI    = "tui"
)

// RunsEnv names the folder runs are kept in, when Config.Dir is empty.
const RunsEnv = "LATH_RUNS"

// ModeEnv is lath's rehearsal switch (`lath plan` and `lath dry-run` set it):
// while it is set, a run is always a rehearsal, --apply or not.
const ModeEnv = "LATH_MODE"

// DefaultDir is where runs are kept by default, relative to the directory
// lath runs in.
const DefaultDir = ".lath/runs"

// Config is what the generated dispatcher passes to Main.
type Config struct {
	// Flows are the definition's flows, by the command that runs them
	// ("deploy", or "ops release" in a namespace).
	Flows map[string]Flow
	// Undo are the undo actions of the definition's own actions. lath's
	// actions (Builtins) are always added.
	Undo []undo.Action
	// Dir is where runs are kept; empty is $LATH_RUNS, else DefaultDir.
	Dir string
	// Stdin, Stdout and Stderr default to the process's own. The flow's output
	// goes to Stdout as JSON; progress and messages go to Stderr.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Interactive says a person answers prompts on Stdin. Nil asks whether
	// Stdin is a terminal.
	Interactive *bool
	// Now is the clock run ids are named by; nil is time.Now.
	Now func() time.Time
}

// env is one Main call.
type env struct {
	cfg    Config
	byName map[string]Flow
	in     *bufio.Reader
	out    io.Writer
	errw   io.Writer
	tty    bool
	dir    string
	now    func() time.Time
}

// Main runs one verb and returns the exit code.
func Main(ctx context.Context, cfg Config, args []string) int {
	e, err := newEnv(cfg)
	if err != nil {
		_, _ = fmt.Fprintln(cfgStderr(cfg), "lath:", err)
		return ExitInternal
	}
	if len(args) == 0 {
		e.usage()
		return ExitUsage
	}
	verb, rest := args[0], args[1:]
	var code int
	switch verb {
	case VerbRun:
		code, err = e.runVerb(ctx, rest, false)
	case VerbTUI:
		code, err = e.runVerb(ctx, rest, true)
	case VerbRuns:
		code, err = e.runsVerb(ctx, rest)
	case VerbResume:
		code, err = e.resumeVerb(ctx, rest)
	case VerbSend:
		code, err = e.sendVerb(ctx, rest)
	case VerbUndo:
		code, err = e.undoVerb(ctx, rest)
	default:
		err = usagef("unknown command %q", verb)
	}
	if err != nil {
		_, _ = fmt.Fprintln(e.errw, "lath:", err)
		if errors.Is(err, ErrUsage) {
			if code == ExitOK {
				code = ExitUsage
			}
		} else if code == ExitOK {
			code = ExitInternal
		}
	}
	return code
}

func cfgStderr(cfg Config) io.Writer {
	if cfg.Stderr != nil {
		return cfg.Stderr
	}
	return os.Stderr
}

func newEnv(cfg Config) (*env, error) {
	e := &env{cfg: cfg, byName: map[string]Flow{}, out: cfg.Stdout, errw: cfgStderr(cfg), dir: cfg.Dir, now: cfg.Now}
	if e.out == nil {
		e.out = os.Stdout
	}
	stdin := cfg.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	e.in = bufio.NewReader(stdin)
	if cfg.Interactive != nil {
		e.tty = *cfg.Interactive
	} else if f, ok := stdin.(*os.File); ok {
		if st, err := f.Stat(); err == nil {
			e.tty = st.Mode()&os.ModeCharDevice != 0
		}
	}
	if e.dir == "" {
		e.dir = os.Getenv(RunsEnv)
	}
	if e.dir == "" {
		e.dir = DefaultDir
	}
	if e.now == nil {
		e.now = time.Now
	}
	for cmd, f := range cfg.Flows {
		if f == nil {
			return nil, fmt.Errorf("flow %q is nil", cmd)
		}
		if err := f.sealed().err(); err != nil {
			return nil, fmt.Errorf("flow %q: %w", cmd, err)
		}
		if prev, ok := e.byName[f.Name()]; ok && prev != f {
			return nil, fmt.Errorf("two flows are named %q; a flow's name must be unique, since runs find their flow by it", f.Name())
		}
		e.byName[f.Name()] = f
	}
	return e, nil
}

func (e *env) usage() {
	_, _ = fmt.Fprintln(e.errw, `usage:
  lath run <flow> [input...] [--apply]   rehearse a flow, or run it with --apply
  lath runs [flow]                       list saved runs
  lath resume <run> [--from=<call>] [--dry-run]
  lath send <run> <signal> <value>       answer a waiting run, then continue it
  lath undo <run> [--skip=<call>,...]    undo what a run made, newest first
  lath tui <flow> [input...] [--apply]   step through a run call by call`)
	cmds := make([]string, 0, len(e.cfg.Flows))
	for c := range e.cfg.Flows {
		cmds = append(cmds, c)
	}
	sort.Strings(cmds)
	if len(cmds) > 0 {
		_, _ = fmt.Fprintf(e.errw, "flows: %s\n", strings.Join(cmds, ", "))
	}
}

// takeFlag removes --name and --name=value from args. It reports the value,
// whether the flag was there, and the rest.
func takeFlag(args []string, name string) (value string, found bool, rest []string) {
	values, found, rest := takeFlags(args, name)
	if len(values) > 0 {
		value = values[len(values)-1]
	}
	return value, found, rest
}

// takeFlags is takeFlag keeping every value given, for a flag that may come
// more than once (--skip).
func takeFlags(args []string, name string) (values []string, found bool, rest []string) {
	for i, a := range args {
		if a == "--" {
			return values, found, append(rest, args[i:]...)
		}
		switch {
		case a == "--"+name:
			found = true
		case strings.HasPrefix(a, "--"+name+"="):
			found = true
			values = append(values, strings.TrimPrefix(a, "--"+name+"="))
		default:
			rest = append(rest, a)
		}
	}
	return values, found, rest
}

// takeSwitch takes a flag that is on when given and takes no value: a value
// is refused, so --apply=false never changes things.
func takeSwitch(args []string, name string) (on bool, rest []string, err error) {
	values, on, rest := takeFlags(args, name)
	if len(values) > 0 {
		return false, nil, usagef("--%s takes no value; leave it out to have it off", name)
	}
	return on, rest, nil
}

// readLine asks a person on the terminal.
func (e *env) readLine(prompt string) (string, error) {
	_, _ = fmt.Fprint(e.errw, prompt)
	line, err := e.in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}
