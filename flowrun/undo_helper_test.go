package flowrun

import (
	"github.com/ubgo/lath/action"
	"github.com/ubgo/workflow/undo"
)

func undoableOf(a action.Action[string, string]) ([]undo.Action, bool) {
	u, ok := undo.Undoable[string, string](a)
	if !ok {
		return nil, false
	}
	return []undo.Action{u}, true
}
