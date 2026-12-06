package lock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/runner"
)

// ErrNoFlock reports that the machine a Runner points at has no flock(1).
var ErrNoFlock = errors.New("lock: flock is not installed where the lock was asked for")

const (
	// markerAcquired is the line the hold script prints once flock succeeds.
	// A marker on stdout rather than an exit code, because success is the
	// case where the command keeps running.
	markerAcquired = "lath-lock-acquired"
	// markerHeld prefixes the holder's record when flock refuses.
	markerHeld = "lath-lock-held "
	// markerNoFlock is printed when flock(1) is missing, so the error can say
	// so instead of quoting a shell's "not found".
	markerNoFlock = "lath-lock-no-flock"
	// releaseGrace bounds how long Release waits for the holder to exit
	// after its stdin closes, before cancelling it outright.
	releaseGrace = 10 * time.Second
)

// holdScript takes and holds an flock(1) for as long as its stdin stays open.
//
// $1 is the lock path, $2 the holder's record (JSON, written into the file
// once the lock is ours so a refused caller can be told who has it), $3 how
// many seconds to wait, 0 for none.
//
// The lock lives on descriptor 9, which `exec cat` inherits: the lock is held
// by an open file, and the kernel drops it the moment the last copy closes.
// So it cannot outlive its holder. When this process's end of stdin closes,
// on Release, on a crash, or on a dropped ssh connection, cat exits and the
// lock is gone. That is why there is no stale detection here: there is
// nothing to go stale.
const holdScript = `set -u
command -v flock >/dev/null 2>&1 || { echo ` + markerNoFlock + `; exit 127; }
mkdir -p -- "$(dirname -- "$1")" || exit 2
umask 022
exec 9>>"$1" || exit 2
if [ "$3" = 0 ]; then flock -n 9; else flock -w "$3" 9; fi || { printf '` + markerHeld + `'; cat -- "$1"; echo; exit 75; }
printf '%s\n' "$2" >"$1"
echo ` + markerAcquired + `
exec cat >/dev/null`

// Hold is an flock held on the machine a Runner points at. Release must be
// called; a deferred Release is the intended shape.
type Hold struct {
	path  string
	where runner.Runner
	info  Info
	stdin *os.File
	done  chan holdResult
	// cancel ends the hold process outright, the fallback when closing its
	// stdin does not end it within releaseGrace.
	cancel   context.CancelFunc
	released bool
}

type holdResult struct {
	res proc.Result
	err error
}

// Path returns the lock file's location on the target.
func (h *Hold) Path() string { return h.path }

// Info returns this holder's own record, as written into the lock file.
func (h *Hold) Info() Info { return h.info }

// AcquireOn takes an flock(1) on path on the machine r points at, and holds it
// until Release, or until this process ends, whichever is first.
//
// Acquire guards a file on THIS machine; AcquireOn is for a resource that
// lives on another one: a build folder on a build host, a deploy on a server
// that two laptops can reach. The lock is the target's own flock, so it also
// excludes any script on that host taking the same flock, which is what lets
// a pipeline and a hand-run shell script agree on one lock file.
//
// The hold is one command that keeps running on the target: `sh` takes the
// lock and then waits on its standard input, which is a pipe from this
// process. Over ssh that pipe is the connection itself, so if this process is
// killed or the connection drops, the lock is released with it rather than
// left behind for somebody to find and delete.
//
// Options: Wait and Note mean what they mean for Acquire. StaleAfter is not
// consulted: an flock cannot outlive its holder, so there is nothing to age
// out. The context bounds the whole hold; cancelling it releases the lock.
//
// Needs `sh` and flock(1) (util-linux) on the target, so a Linux host. macOS
// does not ship flock, and the error says so (ErrNoFlock) rather than failing
// on a shell's "not found".
func AcquireOn(ctx context.Context, r runner.Runner, path string, opts ...Option) (*Hold, error) {
	if path == "" {
		return nil, errors.New("lock: AcquireOn needs a path")
	}
	c := config{}
	for _, o := range opts {
		o(&c)
	}
	where := runner.OrLocal(r)
	self, err := selfInfo(c.note)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(self)
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}

	// An *os.File rather than an io.Pipe, and the difference matters: os/exec
	// hands a file straight to the child as its descriptor, while any other
	// reader gets a copying goroutine that Wait then waits for. That goroutine
	// would block reading our end until Release, so a refused lock, whose
	// command exits at once, would never return.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	out := &markerWriter{acquired: make(chan struct{})}
	var stderr bytes.Buffer
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan holdResult, 1)
	go func() {
		res, err := where.Run(runCtx, "sh",
			[]string{"-c", holdScript, "sh", path, string(payload), waitSeconds(c.wait)},
			proc.Stdin(stdinR), proc.Split(out, &stderr))
		_ = stdinR.Close()
		done <- holdResult{res: res, err: err}
	}()

	select {
	case <-out.acquired:
		return &Hold{path: path, where: where, info: self, stdin: stdinW, done: done, cancel: cancel}, nil
	case ended := <-done:
		cancel()
		_ = stdinW.Close()
		return nil, refusal(path, where, out.String(), stderr.String(), ended)
	}
}

// refusal explains why a hold command ended without taking the lock.
func refusal(path string, where runner.Runner, stdout, stderr string, ended holdResult) error {
	if ended.err != nil {
		return fmt.Errorf("lock: %s %s: %w", path, where.Describe(), ended.err)
	}
	if strings.Contains(stdout, markerNoFlock) {
		return fmt.Errorf("lock: %s %s: %w", path, where.Describe(), ErrNoFlock)
	}
	if i := strings.Index(stdout, markerHeld); i >= 0 {
		record := strings.TrimSpace(stdout[i+len(markerHeld):])
		var holder Info
		if json.Unmarshal([]byte(record), &holder) == nil && holder.PID != 0 {
			record = holder.String()
		}
		if record == "" {
			record = "a holder that left no record"
		}
		return fmt.Errorf("lock: %s %s: %s: %w", path, where.Describe(), record, ErrHeld)
	}
	if strings.Contains(stdout, markerAcquired) {
		// Taken and immediately lost: the hold command ended as soon as it
		// started, so nothing was ever protected.
		return fmt.Errorf("lock: %s %s: the hold ended as soon as it was taken (%s)",
			path, where.Describe(), ended.res)
	}
	return fmt.Errorf("lock: %s %s: %s: %s", path, where.Describe(), ended.res, runner.Tail([]byte(stderr)))
}

// Release drops the lock by closing the hold command's standard input. Safe
// to call more than once.
//
// It reports an error when the hold had already ended before Release, a
// dropped connection or a killed process on the target, because then the lock
// was NOT held for everything between AcquireOn and here, and the caller is
// the only one who can say whether that matters.
func (h *Hold) Release() error {
	if h == nil || h.released {
		return nil
	}
	h.released = true
	defer h.cancel()

	select {
	case ended := <-h.done:
		_ = h.stdin.Close()
		return fmt.Errorf("lock: the hold on %s %s ended before Release (%s): it was not held throughout",
			h.path, h.where.Describe(), describeEnd(ended))
	default:
	}
	_ = h.stdin.Close()
	select {
	case <-h.done:
	case <-time.After(releaseGrace):
		h.cancel()
		<-h.done
	}
	return nil
}

func describeEnd(e holdResult) string {
	if e.err != nil {
		return e.err.Error()
	}
	return e.res.String()
}

// waitSeconds renders Wait for flock -w, rounding up so a sub-second wait
// still waits rather than becoming "do not wait".
func waitSeconds(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	s := int64(d / time.Second)
	if d%time.Second != 0 {
		s++
	}
	return strconv.FormatInt(s, 10)
}

// markerWriter collects the hold command's stdout and signals once the
// acquired marker has been printed.
type markerWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	acquired chan struct{}
	seen     bool
}

func (m *markerWriter) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.buf.Write(p)
	if !m.seen && strings.Contains(m.buf.String(), markerAcquired+"\n") {
		m.seen = true
		close(m.acquired)
	}
	return n, err
}

func (m *markerWriter) String() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buf.String()
}
