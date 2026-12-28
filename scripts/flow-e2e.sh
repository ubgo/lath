#!/usr/bin/env bash
# flow-e2e.sh builds lath and a small definition with flows, then drives the
# real path end to end: lath -> the generated dispatcher -> flowrun.Main.
# It checks a rehearsal, --apply, runs, a parked run answered by send, undo
# (with the definition's UndoActions) and resume of an undo run.
#
# Usage: scripts/flow-e2e.sh <lath checkout> <workflow checkout>
# Run by `task check:contract`. Everything lives in a temporary folder.
set -euo pipefail
root="$(cd "$1" && pwd)"
wf="$(cd "$2" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

(cd "$root/cmd/lath" && go build -o "$tmp/lath" .)

def="$tmp/proj/.lath"
mkdir -p "$def" "$tmp/out"
# The replaces live only in this temporary definition.
cat > "$def/go.mod" <<MOD
module e2edef

go 1.24

require (
	github.com/ubgo/lath/action v0.1.0
	github.com/ubgo/lath/flowrun v0.1.0
	github.com/ubgo/workflow v0.3.0
)

replace (
	github.com/ubgo/lath/action => $root/action
	github.com/ubgo/lath/actions => $root/actions
	github.com/ubgo/lath/flowrun => $root/flowrun
	github.com/ubgo/lath/kit => $root/kit
	github.com/ubgo/workflow => $wf
)
MOD
cat > "$def/flows.go" <<'GO'
package main

import (
	"context"
	"os"
	"path/filepath"

	"github.com/ubgo/lath/action"
	_ "github.com/ubgo/lath/flowrun" // lath runs the flows through it
	"github.com/ubgo/workflow"
	"github.com/ubgo/workflow/undo"
)

type Note struct {
	Dir  string `json:"dir"`
	Name string `json:"name"`
}

var touch = action.New("e2e.touch", func(_ context.Context, n Note) (string, error) {
	p := filepath.Join(n.Dir, n.Name)
	return p, os.WriteFile(p, []byte("x"), 0o600)
}).WithDryRun(func(_ context.Context, n Note) (string, error) {
	return filepath.Join(n.Dir, n.Name), nil
}).WithUndo(func(_ context.Context, _ Note, p string) error {
	return os.Remove(p)
})

// Touch writes a file.
func Touch(ctx workflow.Ctx, n Note) (string, error) {
	return workflow.Do(ctx, "touch", touch, n)
}

var approve = workflow.NewSignal[bool]("approve")

// Gated asks before it writes.
var Gated = workflow.Define("gated", func(ctx workflow.Ctx, n Note) (string, error) {
	ok, err := workflow.Wait(ctx, "approve", approve)
	if err != nil || !ok {
		return "", err
	}
	return workflow.Do(ctx, "touch", touch, n)
}, workflow.Accepts(approve))

// UndoActions are the undos of this definition's actions.
func UndoActions() []undo.Action {
	u, _ := undo.Undoable[Note, string](touch)
	return []undo.Action{u}
}
GO
# Every module is replaced by a local folder, so tidy needs no network.
(cd "$def" && GOWORK=off GOPROXY=off GOFLAGS=-mod=mod go mod tidy)

cd "$tmp/proj"
export XDG_CACHE_HOME="$tmp/cache"
fail() { echo "flow-e2e: $*" >&2; exit 1; }
runid() { sed -n 's/^run \([^ ]*\) (.*/\1/p' "$tmp/err" | head -1; }

"$tmp/lath" run touch --dir="$tmp/out" --name=a 2>"$tmp/err" || fail "rehearsal: $(cat "$tmp/err")"
[ ! -e "$tmp/out/a" ] || fail "the rehearsal wrote the file"

"$tmp/lath" run touch --dir="$tmp/out" --name=a --apply 2>"$tmp/err" || fail "apply: $(cat "$tmp/err")"
[ -e "$tmp/out/a" ] || fail "--apply did not write the file"
id="$(runid)"
[ -n "$id" ] || fail "no run id in: $(cat "$tmp/err")"

"$tmp/lath" runs >"$tmp/runs" 2>&1 || fail "runs: $(cat "$tmp/runs")"
grep -q "$id .*done" "$tmp/runs" || fail "runs does not list $id as done: $(cat "$tmp/runs")"

"$tmp/lath" undo "$id" 2>"$tmp/err" || fail "undo: $(cat "$tmp/err")"
[ ! -e "$tmp/out/a" ] || fail "undo left the file"
"$tmp/lath" runs >"$tmp/runs" 2>&1
undo="$(grep -o "$id/undo-[0-9a-f]*" "$tmp/runs" | head -1)"
[ -n "$undo" ] || fail "runs does not list the undo run: $(cat "$tmp/runs")"
set +e
"$tmp/lath" resume "$undo" 2>"$tmp/err" </dev/null; code=$?
set -e
[ "$code" = 2 ] && grep -q "lath undo $id" "$tmp/err" || fail "resume of an undo run: exit $code, $(cat "$tmp/err")"

set +e
"$tmp/lath" run gated --dir="$tmp/out" --name=b --apply 2>"$tmp/err" </dev/null; code=$?
set -e
[ "$code" = 5 ] || fail "a run that waits: exit $code, $(cat "$tmp/err")"
id="$(runid)"
"$tmp/lath" send "$id" approve true 2>"$tmp/err" || fail "send: $(cat "$tmp/err")"
[ -e "$tmp/out/b" ] || fail "send did not carry the run on"
echo "flow-e2e: ok"
