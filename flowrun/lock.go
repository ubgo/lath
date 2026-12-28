package flowrun

import (
	"context"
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
	note := lock.Note("lath " + f.Name())
	if t, ok := in.(Target); ok {
		host, path := t.LockOn()
		if path == "" {
			return nil, fmt.Errorf("the input of %s names its machine but no lock path (Target.LockOn)", f.Name())
		}
		var r runner.Runner = runner.Local{}
		if host.Addr != "" {
			r = runner.Remote{Host: host}
		}
		h, err := lock.AcquireOn(ctx, r, path, note)
		if err != nil {
			return nil, fmt.Errorf("another run holds %s %s: %w", path, r.Describe(), err)
		}
		return func() { _ = h.Release() }, nil
	}
	if err := e.runsDir(); err != nil {
		return nil, err
	}
	name := strings.NewReplacer(" ", ".", "/", ".").Replace(f.Name())
	path := filepath.Join(e.dir, ".lock."+name)
	l, err := lock.Acquire(ctx, path, note)
	if err != nil {
		return nil, fmt.Errorf("another run of %s holds %s: %w", f.Name(), path, err)
	}
	return func() { _ = l.Release() }, nil
}
