package docker

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "image inspect", Exit: 1, Stderr: "Error: No such image: reg.example/shop:abc1234"}}}
	ctx, _ := logCtx()
	img, err := build(ctx, f, BuildInput{Repository: "reg.example/shop", Tag: "abc1234"})
	if err != nil {
		t.Fatal(err)
	}
	if img.Image != "reg.example/shop:abc1234" || !img.Created {
		t.Fatalf("built = %+v", img)
	}
	if !f.Ran("docker build -t reg.example/shop:abc1234") {
		t.Fatalf("commands = %v", f.Commands())
	}
}

// A tag that was there before (a redeploy, a rollback) is not this run's:
// its undo keeps it.
func TestBuildDoesNotClaimATagThatWasThere(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "image inspect", Stdout: `[{"Os":"linux"}]`}}}
	ctx, log := logCtx()
	img, err := build(ctx, f, BuildInput{Repository: "r", Tag: "old"})
	if err != nil || img.Created || img.Image != "r:old" {
		t.Fatalf("built = %+v, %v", img, err)
	}
	f = &runner.Fake{}
	if err := unbuild(ctx, f, img); err != nil {
		t.Fatal(err)
	}
	if len(f.Commands()) != 0 || !strings.Contains(log.String(), "kept image r:old") {
		t.Fatalf("undo of a tag that was there: %v, %q", f.Commands(), log.String())
	}
	f = &runner.Fake{}
	if err := unbuild(ctx, f, Built{Image: "r:new", Created: true}); err != nil || !f.Ran("image rm r:new") {
		t.Fatalf("undo of a tag this run made: %v, %v", err, f.Commands())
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
	if err != nil || img.Image != "r:t" {
		t.Fatalf("dry run = %+v, %v", img, err)
	}
	if !strings.Contains(log.String(), "would run") || !strings.Contains(log.String(), "docker build -t r:t") {
		t.Fatalf("dry run said %q", log.String())
	}
}

func TestBuildUndoKeepsGoneAndInUseImages(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "image rm", Exit: 1, Stderr: "Error: No such image: r:t"}}}
	if err := removeImage(context.Background(), f, "r:t"); err != nil {
		t.Fatalf("gone image: %v", err)
	}
	f = &runner.Fake{Reply: []runner.Scripted{{Match: "image rm", Exit: 1, Stderr: "conflict: unable to remove repository reference \"r:t\" (must force) - container abc is using its referenced image"}}}
	ctx, log := logCtx()
	if err := removeImage(ctx, f, "r:t"); err != nil {
		t.Fatalf("an image another deploy's container uses must be kept, not fail the undo: %v", err)
	}
	if !strings.Contains(log.String(), "kept image r:t") {
		t.Fatalf("the undo did not say it kept the image: %q", log.String())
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

// ours answers the ownership look of startIn's container: lath's label for
// the app and the release's image.
var ours = runner.Scripted{Match: "Config.Labels", Stdout: "shop|r:abc1234"}

// A container with the release's name that lath did not start for this app,
// or that runs another image, is neither kept nor cleared.
func TestStartRefusesAContainerItDoesNotOwn(t *testing.T) {
	for _, tc := range []struct{ owner, state string }{
		{"|r:abc1234", running},    // no lath label
		{"api|r:abc1234", exited0}, // another app's
		{"shop|r:other", running},  // another image under this release
	} {
		f := &runner.Fake{Reply: []runner.Scripted{{Match: "Config.Labels", Stdout: tc.owner}, {Match: "docker inspect", Stdout: tc.state}}}
		_, err := start(context.Background(), f, startIn())
		if !errors.Is(err, ErrNotOurs) {
			t.Fatalf("%q: err %v", tc.owner, err)
		}
		if f.Ran("docker rm") || f.Ran("docker run") || f.Ran("docker stop") {
			t.Fatalf("%q: touched it: %v", tc.owner, f.Commands())
		}
	}
}

func TestStartAgainFindsTheRunningContainer(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{ours, {Match: "docker inspect", Stdout: running}}}
	if _, err := start(context.Background(), f, startIn()); err != nil {
		t.Fatal(err)
	}
	if f.Ran("docker run") {
		t.Fatalf("a second container was started: %v", f.Commands())
	}
}

func TestStartReplacesAStoppedContainerOfItsName(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{ours, {Match: "docker inspect", Stdout: exited0}}}
	if _, err := start(context.Background(), f, startIn()); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(f.Commands(), "\n")
	if !strings.Contains(cmds, "docker rm shop-abc1234\ndocker run") {
		t.Fatalf("commands = %v", f.Commands())
	}
}

func TestStartUndoStopsThenRemoves(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{ours, {Match: "docker inspect", Stdout: running}}}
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
	f := &runner.Fake{Reply: []runner.Scripted{ours, {Match: "docker inspect", Stdout: running}}}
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

// A wait that runs out is a definite failure, so undo of the run does not
// count it as a call that may have done something.
func TestWaitHealthyTimeoutIsPermanent(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: "true false 0 0 starting"}}}
	_, err := waitHealthy(context.Background(), f, HealthInput{App: App{Container: "a"}, Timeout: 30 * time.Millisecond}, time.Now)
	var p interface{ Permanent() bool }
	if !errors.Is(err, ErrUnhealthy) || !errors.As(err, &p) || !p.Permanent() {
		t.Fatalf("a timed-out wait: %v", err)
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
	f = &runner.Fake{Reply: []runner.Scripted{ours, {Match: "docker inspect", Stdout: running}}}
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

// Undo refuses a call a crash cut off unless its action is keyed, so only
// actions whose retry makes the same one thing may say they are.
func TestKeyedActions(t *testing.T) {
	keyed := map[string]bool{
		Build.Name():        Build.Keyed(),
		WaitHealthy.Name():  WaitHealthy.Keyed(),
		Start.Name():        Start.Keyed(),
		StopPrevious.Name(): StopPrevious.Keyed(),
		Push.Name():         Push.Keyed(),
		RunOnce.Name():      RunOnce.Keyed(),
	}
	want := map[string]bool{
		Build.Name(): true, WaitHealthy.Name(): true,
		Start.Name(): false, StopPrevious.Name(): false, Push.Name(): false, RunOnce.Name(): false,
	}
	for name, got := range keyed {
		if got != want[name] {
			t.Errorf("%s keyed = %v, want %v", name, got, want[name])
		}
	}
}

// A probe that never answers 2xx is a definite failure, like a container
// that never turns healthy, so undo does not stop at it.
func TestWaitHealthyProbeTimeoutIsPermanent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	_, err := waitHealthy(context.Background(), &runner.Fake{}, HealthInput{App: App{Container: "a"}, Probe: srv.URL, Timeout: 50 * time.Millisecond}, time.Now)
	var p interface{ Permanent() bool }
	if !errors.Is(err, ErrUnhealthy) || !errors.As(err, &p) || !p.Permanent() {
		t.Fatalf("a timed-out probe: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = waitHealthy(ctx, &runner.Fake{}, HealthInput{App: App{Container: "a"}, Probe: srv.URL, Timeout: time.Second}, time.Now)
	if err == nil || errors.As(err, &p) {
		t.Fatalf("a probe cut off by the caller must not be definite: %v", err)
	}
}

// A moving tag names no one release, so Start refuses it.
func TestStartRefusesLatest(t *testing.T) {
	in := StartInput{Name: "shop", Image: "r:latest"}
	if err := in.check(); err == nil || !strings.Contains(err.Error(), "latest") {
		t.Fatalf("err = %v", err)
	}
}

// A restart resets health to starting, so a crash loop of a container with a
// healthcheck is still seen as one, not waited out.
func TestWaitHealthySeesACrashLoopThroughStarting(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "docker inspect", Stdout: "true true 0 1 starting"}}}
	_, err := waitHealthy(context.Background(), f, HealthInput{App: App{Container: "shop-a"}, Timeout: 300 * time.Millisecond}, time.Now)
	if !errors.Is(err, ErrUnhealthy) || !strings.Contains(err.Error(), "crash-looping") {
		t.Fatalf("err = %v", err)
	}
}
