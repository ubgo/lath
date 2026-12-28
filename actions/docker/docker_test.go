package docker

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/lath/action"
	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/runner"
)

func logCtx() (context.Context, *bytes.Buffer) {
	var b bytes.Buffer
	return action.WithLog(context.Background(), &b), &b
}

func TestBuildTagsByRelease(t *testing.T) {
	f := &runner.Fake{}
	ctx, _ := logCtx()
	img, err := build(ctx, f, BuildInput{Repository: "reg.example/shop", Tag: "abc1234"})
	if err != nil {
		t.Fatal(err)
	}
	if img != "reg.example/shop:abc1234" {
		t.Fatalf("image = %q", img)
	}
	if !f.Ran("docker build -t reg.example/shop:abc1234") {
		t.Fatalf("commands = %v", f.Commands())
	}
}

func TestBuildRefusesAMissingTag(t *testing.T) {
	if _, err := build(context.Background(), &runner.Fake{}, BuildInput{Repository: "r"}); err == nil {
		t.Fatal("a build without a tag was accepted")
	}
}

func TestBuildDryRunWritesNothing(t *testing.T) {
	ctx, log := logCtx()
	img, err := Build.DryRun(ctx, BuildInput{Repository: "r", Tag: "t"})
	if err != nil || img != "r:t" {
		t.Fatalf("dry run = %q, %v", img, err)
	}
	if !strings.Contains(log.String(), "would run") || !strings.Contains(log.String(), "docker build -t r:t") {
		t.Fatalf("dry run said %q", log.String())
	}
}

func TestBuildUndoTreatsAGoneImageAsRemoved(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "image rm", Exit: 1, Stderr: "Error: No such image: r:t"}}}
	if err := removeImage(context.Background(), f, "r:t"); err != nil {
		t.Fatalf("gone image: %v", err)
	}
	f = &runner.Fake{Reply: []runner.Scripted{{Match: "image rm", Exit: 1, Stderr: "conflict: unable to remove repository reference \"r:t\" (must force) - container abc is using its referenced image"}}}
	if err := removeImage(context.Background(), f, "r:t"); err == nil {
		t.Fatal("an image in use was reported removed")
	}
	if f.Ran("--force") || f.Ran(" -f") {
		t.Fatalf("undo forced the removal: %v", f.Commands())
	}
}

func TestPushRefusesNoImage(t *testing.T) {
	if _, err := push(context.Background(), &runner.Fake{}, PushInput{}); err == nil {
		t.Fatal("push without an image was accepted")
	}
}

const (
	running = "true false 0 0 none"
	exited0 = "false false 0 0 none"
)

func startIn() StartInput {
	return StartInput{Name: "shop", Release: "abc1234", Image: "r:abc1234", Port: 8080}
}

func TestStartRunsOneContainerPerRelease(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Exit: 1, Stderr: "No such object"}}}
	ctx, _ := logCtx()
	app, err := start(ctx, f, startIn())
	if err != nil {
		t.Fatal(err)
	}
	if app.Container != "shop-abc1234" || app.Prefix != "shop-" {
		t.Fatalf("app = %+v", app)
	}
	if !f.Ran("docker run -d --name shop-abc1234") || !f.Ran("-p 127.0.0.1::8080") {
		t.Fatalf("commands = %v", f.Commands())
	}
}

func TestStartAgainFindsTheRunningContainer(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: running}}}
	if _, err := start(context.Background(), f, startIn()); err != nil {
		t.Fatal(err)
	}
	if f.Ran("docker run") {
		t.Fatalf("a second container was started: %v", f.Commands())
	}
}

func TestStartReplacesAStoppedContainerOfItsName(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: exited0}}}
	if _, err := start(context.Background(), f, startIn()); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(f.Commands(), "\n")
	if !strings.Contains(cmds, "docker rm shop-abc1234\ndocker run") {
		t.Fatalf("commands = %v", f.Commands())
	}
}

func TestStartUndoStopsThenRemoves(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: running}}}
	if err := remove(context.Background(), f, "shop-abc1234", time.Second); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(f.Commands(), "\n")
	if !strings.Contains(cmds, "docker stop --time 1 shop-abc1234\ndocker rm shop-abc1234") {
		t.Fatalf("commands = %v", f.Commands())
	}
	// Gone already: done, nothing stopped.
	f = &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Exit: 1, Stderr: "No such object"}}}
	if err := remove(context.Background(), f, "shop-abc1234", 0); err != nil {
		t.Fatalf("gone container: %v", err)
	}
	if f.Ran("docker stop") {
		t.Fatalf("stopped a missing container: %v", f.Commands())
	}
}

func clock(step time.Duration) func() time.Time {
	t0 := time.Unix(0, 0)
	return func() time.Time { t0 = t0.Add(step); return t0 }
}

func TestWaitHealthyNeedsUptime(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: running}}}
	in := HealthInput{App: App{Container: "shop-a"}, Settle: 10 * time.Millisecond, Timeout: 5 * time.Second}
	if _, err := waitHealthy(context.Background(), f, in, clock(20*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n := len(f.Commands()); n < 2 {
		t.Fatalf("settled after %d inspect(s); one look cannot see uptime", n)
	}
}

func TestWaitHealthyCrashLoopIsPermanent(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: "true true 3 1 none"}}}
	_, err := waitHealthy(context.Background(), f, HealthInput{App: App{Container: "shop-a"}, Timeout: time.Second}, time.Now)
	if !errors.Is(err, ErrUnhealthy) {
		t.Fatalf("err = %v", err)
	}
	var p interface{ Permanent() bool }
	if !errors.As(err, &p) || !p.Permanent() {
		t.Fatalf("a crash loop is retried: %v", err)
	}
}

func TestWaitHealthyTrustsTheHealthcheck(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: "true false 0 0 unhealthy"}}}
	if _, err := waitHealthy(context.Background(), f, HealthInput{App: App{Container: "a"}, Timeout: time.Second}, time.Now); !errors.Is(err, ErrUnhealthy) {
		t.Fatalf("err = %v", err)
	}
	f = &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: "true false 0 0 healthy"}}}
	if _, err := waitHealthy(context.Background(), f, HealthInput{App: App{Container: "a"}, Timeout: time.Second}, time.Now); err != nil {
		t.Fatal(err)
	}
}

func TestWaitHealthyDryRunDoesNotLook(t *testing.T) {
	ctx, log := logCtx()
	if _, err := WaitHealthy.DryRun(ctx, HealthInput{App: App{Container: "shop-a"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "would wait for shop-a") {
		t.Fatalf("dry run said %q", log.String())
	}
}

func keep() App { return App{Container: "shop-new", Prefix: "shop-"} }

func TestStopPreviousRetiresOnlyOwnOldReleases(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{
		{Match: "docker ps", Stdout: "shop-old\nshop-new\nmyshop-x\nshop-worker-abc\n"},
		{Match: "docker inspect", Stdout: running},
	}}
	got, err := stopPrevious(context.Background(), f, StopInput{Keep: keep()}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Containers) != 1 || got.Containers[0] != "shop-old" {
		t.Fatalf("retired %v", got.Containers)
	}
	if f.Ran("docker stop --time 10 shop-new") || f.Ran("docker stop --time 10 myshop-x") || f.Ran("shop-worker-abc") {
		t.Fatalf("stopped a container it should keep: %v", f.Commands())
	}
	// Only containers Start labelled for this app are listed.
	if !f.Ran("--filter label=lath.app=shop") {
		t.Fatalf("stopped a container it should keep: %v", f.Commands())
	}
}

func TestStopPreviousRefusesNoPrefix(t *testing.T) {
	if _, err := stopPrevious(context.Background(), &runner.Fake{}, StopInput{Keep: App{Container: "x"}}, false); err == nil {
		t.Fatal("an empty prefix was accepted")
	}
}

func TestStopPreviousDryRunStopsNothing(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker ps", Stdout: "shop-old\nshop-new\n"}}}
	ctx, log := logCtx()
	got, err := stopPrevious(ctx, f, StopInput{Keep: keep()}, true)
	if err != nil || len(got.Containers) != 1 {
		t.Fatalf("dry run = %v, %v", got, err)
	}
	if f.Ran("docker stop") || f.Ran("docker rm") {
		t.Fatalf("dry run stopped something: %v", f.Commands())
	}
	if !strings.Contains(log.String(), "would stop and remove shop-old") {
		t.Fatalf("dry run said %q", log.String())
	}
	// A machine that cannot answer still rehearses.
	f = &runner.Fake{Fail: errors.New("no docker")}
	if _, err := stopPrevious(ctx, f, StopInput{Keep: keep()}, true); err != nil {
		t.Fatalf("dry run failed on an unreachable machine: %v", err)
	}
}

func TestRunOnceRemovesItsContainer(t *testing.T) {
	f := &runner.Fake{}
	if _, err := runOnce(context.Background(), f, RunOnceInput{Image: "r:t", Cmd: []string{"migrate"}}); err != nil {
		t.Fatal(err)
	}
	if !f.Ran("docker run --rm r:t migrate") {
		t.Fatalf("commands = %v", f.Commands())
	}
	f = &runner.Fake{Reply: []runner.Scripted{{Match: "docker run", Exit: 2}}}
	if _, err := runOnce(context.Background(), f, RunOnceInput{Image: "r:t", Cmd: []string{"migrate"}}); err == nil {
		t.Fatal("a failed command was reported done")
	}
}

func TestActionsAreWired(t *testing.T) {
	if !Build.CanUndo() || !Start.CanUndo() || StopPrevious.CanUndo() || Push.CanUndo() {
		t.Fatal("undo wiring changed")
	}
	for _, ok := range []bool{Build.CanDryRun(), Push.CanDryRun(), Start.CanDryRun(), WaitHealthy.CanDryRun(), StopPrevious.CanDryRun(), RunOnce.CanDryRun()} {
		if !ok {
			t.Fatal("an action has no dry run")
		}
	}
}

func TestStartTakesTheReleaseFromTheImageTag(t *testing.T) {
	in := startIn()
	in.Release = ""
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Exit: 1}}}
	app, err := start(context.Background(), f, in)
	if err != nil {
		t.Fatal(err)
	}
	if app.Container != "shop-abc1234" || app.Addr != "shop-abc1234:8080" {
		t.Fatalf("app = %+v", app)
	}
	in.Image = "r"
	if _, err := start(context.Background(), f, in); err == nil {
		t.Fatal("an untagged image with no release was accepted")
	}
}

// TestWaitHealthyUndoesNothing: the health wait has an undo that does
// nothing, so undoing a deploy passes it instead of refusing it as an effect.
func TestWaitHealthyUndoesNothing(t *testing.T) {
	if !WaitHealthy.CanUndo() {
		t.Fatal("WaitHealthy has no undo; lath undo would refuse every deploy at it")
	}
	ctx := context.Background()
	if err := WaitHealthy.Undo(ctx, HealthInput{App: App{Container: "shop-1"}}, App{Container: "shop-1"}); err != nil {
		t.Fatal(err)
	}
}

// TestStartRefusesAReleaseWithTheSeparator: a release with "-" in it could
// make one app's container look like another's release to StopPrevious.
func TestStartRefusesAReleaseWithTheSeparator(t *testing.T) {
	in := startIn()
	in.Release = "worker-abc"
	ctx, _ := logCtx()
	if _, err := start(ctx, &runner.Fake{}, in); err == nil || !strings.Contains(err.Error(), "must not contain") {
		t.Fatalf("err = %v", err)
	}
}

// TestStartMarksWhatItCreated: a container this Start ran is Created and
// labelled for its app; one found running is not Created, and undo leaves it.
func TestStartMarksWhatItCreated(t *testing.T) {
	ctx, _ := logCtx()
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Exit: 1, Stderr: "No such object"}}}
	app, err := start(ctx, f, startIn())
	if err != nil || !app.Created {
		t.Fatalf("app %+v, err %v", app, err)
	}
	if !f.Ran("--label lath.app=shop") {
		t.Fatalf("no app label: %v", f.Commands())
	}
	f = &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: running}}}
	app, err = start(ctx, f, startIn())
	if err != nil || app.Created {
		t.Fatalf("a running container was marked created: %+v, %v", app, err)
	}
	if err := undoStart(ctx, f, startIn(), app); err != nil || f.Ran("docker stop") || f.Ran("docker rm") {
		t.Fatalf("undo removed a container it did not create: %v, %v", err, f.Commands())
	}
	in := startIn()
	in.Labels = map[string]string{"lath.app": "other"}
	if _, err := start(ctx, &runner.Fake{}, in); err == nil {
		t.Fatal("a Labels entry for the app label was accepted")
	}
}

// TestWaitHealthyIgnoresOldRestarts: restarts from before the wait began are
// history, not a crash loop; a new one is.
func TestWaitHealthyIgnoresOldRestarts(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: "true false 2 0 none"}}}
	if _, err := waitHealthy(context.Background(), f, HealthInput{App: App{Container: "shop-a"}, Settle: 3 * time.Second, Timeout: time.Minute}, clock(2*time.Second)); err != nil {
		t.Fatalf("old restarts failed the check: %v", err)
	}
	seq := &inspectSeq{replies: []string{"true false 2 0 none", "true false 3 1 none"}}
	if _, err := waitHealthy(context.Background(), seq, HealthInput{App: App{Container: "shop-a"}, Settle: time.Hour, Timeout: time.Minute}, clock(time.Second)); !errors.Is(err, ErrUnhealthy) {
		t.Fatalf("a new restart passed: %v", err)
	}
}

// inspectSeq answers each docker inspect with the next reply, then the last.
type inspectSeq struct {
	replies []string
	n       int
}

func (q *inspectSeq) Run(context.Context, string, []string, ...proc.Option) (proc.Result, error) {
	r := q.replies[min(q.n, len(q.replies)-1)]
	q.n++
	return proc.Result{Stdout: []byte(r)}, nil
}

func (q *inspectSeq) Describe() string { return "locally" }
