package flowrun

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ubgo/lath/kit/lock"
	"github.com/ubgo/lath/kit/runner"
)

// lock takes the run's lock: the Target's flock on its machine, or a lock
// file per flow in the runs folder. It fails at once when another run holds
// it, naming who.
func (e *env) lock(ctx context.Context, f Flow, in any) (func(), error) {
	return e.lockFlow(ctx, f.Name(), in)
}

// lockFlow is lock by the flow's name; in is nil when the flow is no longer
// defined, so only the runs folder's lock can be taken.
func (e *env) lockFlow(ctx context.Context, flow string, in any) (func(), error) {
	note := lock.Note("lath " + flow)
	if t, ok := in.(Target); ok {
		host, path := t.LockOn()
		if path == "" {
			return nil, fmt.Errorf("the input of %s names its machine but no lock path (Target.LockOn)", flow)
		}
		var r runner.Runner = runner.Local{}
		if host.Addr != "" {
			r = runner.Remote{Host: host}
		}
		h, err := lock.AcquireOn(ctx, r, path, note)
		if err != nil {
			return nil, lockErr(path+" "+r.Describe(), flow, err)
		}
		return func() { _ = h.Release() }, nil
	}
	if err := e.runsDir(); err != nil {
		return nil, err
	}
	name := strings.NewReplacer(" ", ".", "/", ".").Replace(flow)
	path := filepath.Join(e.dir, ".lock."+name)
	l, err := lock.Acquire(ctx, path, note)
	if err != nil {
		return nil, lockErr(path, flow, err)
	}
	return func() { _ = l.Release() }, nil
}

// lockErr says why the lock was not taken: another run holds it, or taking
// it failed (ssh, permissions, no flock), which is a different fix.
func lockErr(where, flow string, err error) error {
	if errors.Is(err, lock.ErrHeld) {
		return fmt.Errorf("another run of %s holds %s: %w", flow, where, err)
	}
	return fmt.Errorf("could not take the lock %s for %s: %w", where, flow, err)
}
