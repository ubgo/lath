package action_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/lath/action"
)

// The interfaces workflow.Do and the undo library look for, copied here so
// this package keeps its promise of importing nothing outside the standard
// library. A method renamed on Action fails to compile these assertions.
type (
	workflowAction[In, Out any] interface {
		Name() string
		Run(ctx context.Context, in In) (Out, error)
	}
	dryRunner[In, Out any] interface {
		CanDryRun() bool
		DryRun(ctx context.Context, in In) (Out, error)
	}
	undoer[In, Out any] interface {
		CanUndo() bool
		Undo(ctx context.Context, in In, out Out) error
	}
	keyed    interface{ Keyed() bool }
	readOnly interface{ ReadOnly() bool }
)

var (
	_ workflowAction[string, int] = action.Action[string, int]{}
	_ dryRunner[string, int]      = action.Action[string, int]{}
	_ undoer[string, int]         = action.Action[string, int]{}
	_ keyed                       = action.Action[string, int]{}
	_ readOnly                    = action.Action[string, int]{}
)

func length(_ context.Context, s string) (int, error) { return len(s), nil }

func TestRunAndName(t *testing.T) {
	a := action.New("text.length", length)
	if a.Name() != "text.length" {
		t.Fatalf("name %q", a.Name())
	}
	n, err := a.Run(context.Background(), "abc")
	if err != nil || n != 3 {
		t.Fatalf("got %d, %v", n, err)
	}
}

func TestZeroActionFailsInsteadOfPanicking(t *testing.T) {
	var a action.Action[string, int]
	if _, err := a.Run(context.Background(), "x"); !errors.Is(err, action.ErrNoRun) {
		t.Fatalf("got %v", err)
	}
	if err := a.Undo(context.Background(), "x", 1); !errors.Is(err, action.ErrNoUndo) {
		t.Fatalf("got %v", err)
	}
}

func TestDryRunNeverDoesTheRealThing(t *testing.T) {
	ran := false
	a := action.New("thing.make", func(context.Context, string) (int, error) { ran = true; return 1, nil })
	if a.CanDryRun() {
		t.Fatal("an action with no dry run and no read-only mark claims it can rehearse")
	}
	if _, err := a.DryRun(context.Background(), "x"); err == nil || ran {
		t.Fatalf("dry run of a writer: err %v, ran %v", err, ran)
	}

	var said bytes.Buffer
	ctx := action.WithLog(context.Background(), &said)
	b := a.WithDryRun(func(ctx context.Context, s string) (int, error) {
		action.Logf(ctx, "would make %s", s)
		return 0, nil
	})
	if !b.CanDryRun() {
		t.Fatal("WithDryRun not seen")
	}
	if _, err := b.DryRun(ctx, "x"); err != nil || ran {
		t.Fatalf("err %v, ran %v", err, ran)
	}
	if !strings.Contains(said.String(), "would make x") {
		t.Fatalf("log %q", said.String())
	}
	if a.CanDryRun() {
		t.Fatal("WithDryRun changed the original: With methods must copy")
	}
}

func TestReadOnlyRehearsesForReal(t *testing.T) {
	a := action.Read("text.length", length)
	if !a.ReadOnly() || !a.CanDryRun() {
		t.Fatal("Read did not mark the action read-only")
	}
	if n, err := a.DryRun(context.Background(), "abcd"); err != nil || n != 4 {
		t.Fatalf("got %d, %v", n, err)
	}
	if action.New("x", length).ReadOnly() {
		t.Fatal("New is read-only")
	}
}

func TestUndoGetsInputAndOutput(t *testing.T) {
	var got string
	a := action.New("text.length", length).WithUndo(func(_ context.Context, in string, out int) error {
		got = strings.Repeat(in, out)
		return nil
	})
	if !a.CanUndo() {
		t.Fatal("WithUndo not seen")
	}
	if err := a.Undo(context.Background(), "ab", 2); err != nil || got != "abab" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestKeyed(t *testing.T) {
	if action.New("x", length).Keyed() || !action.New("x", length).WithKey().Keyed() {
		t.Fatal("WithKey not seen")
	}
}

func TestLogWithoutAWriterDiscards(t *testing.T) {
	if action.Log(context.Background()) == nil {
		t.Fatal("Log returned nil")
	}
	action.Logf(context.Background(), "nobody sees %d", 1)
}
