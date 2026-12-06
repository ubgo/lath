package lock_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/lath/kit/lock"
	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/runner"
)

// needFlock skips where the real thing cannot run: AcquireOn's whole point is
// a target's flock(1), and a fake would only prove the command line.
func needFlock(t *testing.T) {
	t.Helper()
	if !proc.Exists("flock") || !proc.Exists("sh") {
		t.Skip("flock(1) and sh are needed for AcquireOn")
	}
}

func TestAcquireOnHoldsUntilRelease(t *testing.T) {
	needFlock(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sub", "build.lock")

	first, err := lock.AcquireOn(ctx, runner.Local{}, path, lock.Note("deploy staging"))
	if err != nil {
		t.Fatalf("first AcquireOn: %v", err)
	}
	if first.Path() != path || first.Info().Note != "deploy staging" {
		t.Fatalf("unexpected hold: %s %+v", first.Path(), first.Info())
	}

	_, err = lock.AcquireOn(ctx, runner.Local{}, path)
	if !errors.Is(err, lock.ErrHeld) {
		t.Fatalf("second AcquireOn: want ErrHeld, got %v", err)
	}
	if !strings.Contains(err.Error(), "deploy staging") {
		t.Fatalf("refusal should name the holder's note: %v", err)
	}

	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("second Release should be a no-op: %v", err)
	}

	again, err := lock.AcquireOn(ctx, runner.Local{}, path)
	if err != nil {
		t.Fatalf("AcquireOn after Release: %v", err)
	}
	if err := again.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestAcquireOnWaitsForTheHolder(t *testing.T) {
	needFlock(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "build.lock")

	first, err := lock.AcquireOn(ctx, runner.Local{}, path)
	if err != nil {
		t.Fatalf("AcquireOn: %v", err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = first.Release()
	}()
	second, err := lock.AcquireOn(ctx, runner.Local{}, path, lock.Wait(10*time.Second))
	if err != nil {
		t.Fatalf("waiting AcquireOn: %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestAcquireOnIsReleasedWhenTheContextEnds(t *testing.T) {
	needFlock(t)
	path := filepath.Join(t.TempDir(), "build.lock")

	ctx, cancel := context.WithCancel(context.Background())
	held, err := lock.AcquireOn(ctx, runner.Local{}, path)
	if err != nil {
		t.Fatalf("AcquireOn: %v", err)
	}
	cancel()

	// The holder is gone, so a waiting caller gets the lock without anyone
	// calling Release: nothing is left behind to go stale.
	next, err := lock.AcquireOn(context.Background(), runner.Local{}, path, lock.Wait(10*time.Second))
	if err != nil {
		t.Fatalf("AcquireOn after cancel: %v", err)
	}
	_ = next.Release()

	// Release of the cancelled hold reports that it was not held throughout.
	if err := held.Release(); err == nil || !strings.Contains(err.Error(), "ended before Release") {
		t.Fatalf("Release after the hold ended: want an error saying so, got %v", err)
	}
}

func TestAcquireOnReportsAHolderFromTheTarget(t *testing.T) {
	fake := &runner.Fake{Reply: []runner.Scripted{{
		Match:  "sh -c",
		Stdout: `lath-lock-held {"pid":42,"started":"0001-01-01T00:00:00Z","since":"2026-01-02T03:04:05Z","host":"build-1","note":"deploy prod"}` + "\n",
		Exit:   75,
	}}}
	_, err := lock.AcquireOn(context.Background(), fake, "/srv/acme/build.lock")
	if !errors.Is(err, lock.ErrHeld) {
		t.Fatalf("want ErrHeld, got %v", err)
	}
	for _, want := range []string{"pid 42 on build-1", "deploy prod", "/srv/acme/build.lock", "on the fake runner"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q should contain %q", err, want)
		}
	}
	cmd := fake.Commands()[0]
	if !strings.HasPrefix(cmd, "sh -c ") || !strings.Contains(cmd, "/srv/acme/build.lock") || !strings.HasSuffix(cmd, " 0") {
		t.Fatalf("unexpected command line: %s", cmd)
	}
}

func TestAcquireOnSaysWhenFlockIsMissing(t *testing.T) {
	fake := &runner.Fake{Reply: []runner.Scripted{{Match: "sh -c", Stdout: "lath-lock-no-flock\n", Exit: 127}}}
	_, err := lock.AcquireOn(context.Background(), fake, "/srv/acme/build.lock")
	if !errors.Is(err, lock.ErrNoFlock) {
		t.Fatalf("want ErrNoFlock, got %v", err)
	}
}

func TestAcquireOnRoundsTheWaitUp(t *testing.T) {
	fake := &runner.Fake{Reply: []runner.Scripted{{Match: "sh -c", Stdout: "lath-lock-held \n", Exit: 75}}}
	_, err := lock.AcquireOn(context.Background(), fake, "/x.lock", lock.Wait(1500*time.Millisecond))
	if !errors.Is(err, lock.ErrHeld) || !strings.Contains(err.Error(), "a holder that left no record") {
		t.Fatalf("want ErrHeld with no record, got %v", err)
	}
	if cmd := fake.Commands()[0]; !strings.HasSuffix(cmd, " 2") {
		t.Fatalf("1.5s should wait 2 seconds: %s", cmd)
	}
}

func TestAcquireOnNeedsAPath(t *testing.T) {
	if _, err := lock.AcquireOn(context.Background(), runner.Local{}, ""); err == nil {
		t.Fatal("an empty path must be refused")
	}
}

func TestAcquireOnReportsACommandThatCannotStart(t *testing.T) {
	fake := &runner.Fake{Fail: errors.New("host did not answer")}
	_, err := lock.AcquireOn(context.Background(), fake, "/x.lock")
	if err == nil || !strings.Contains(err.Error(), "host did not answer") {
		t.Fatalf("want the start failure, got %v", err)
	}
}
