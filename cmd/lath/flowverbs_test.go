package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeFlowDef writes a .lath definition in the current folder.
func writeFlowDef(t *testing.T, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(definitionDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFlowCommandFindsFlowsOnly: lath tui hands a flow (root or namespaced)
// to flowrun's stepper, and leaves plain targets to the debug session.
func TestFlowCommandFindsFlowsOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFlowDef(t, map[string]string{
		goModFile:  "module d",
		"a.go":     "package main\nimport \"github.com/ubgo/workflow\"\n\n// Deploy ships it.\nfunc Deploy(ctx workflow.Ctx, in string) (string, error) { return in, nil }\n\n// Build builds.\nfunc Build() error { return nil }\n",
		"ops/r.go": "package ops\nimport \"github.com/ubgo/workflow\"\n\n// Release releases.\nfunc Release(ctx workflow.Ctx, in string) (string, error) { return in, nil }\n",
	})
	if c, rest, ok := flowCommand([]string{"Deploy", "prod", "--apply"}); !ok || c != "deploy" || !slices.Equal(rest, []string{"prod", "--apply"}) {
		t.Fatalf("root flow: %q %v %v", c, rest, ok)
	}
	if c, rest, ok := flowCommand([]string{"ops", "release", "x"}); !ok || c != "ops"+commandSeparator+"release" || !slices.Equal(rest, []string{"x"}) {
		t.Fatalf("namespaced flow: %q %v %v", c, rest, ok)
	}
	if _, _, ok := flowCommand([]string{"build"}); ok {
		t.Fatal("a plain target was taken for a flow")
	}
}

// TestRunVerbsNeedAFlow: runs, resume, send and undo refuse a definition
// with no flows instead of building it.
func TestRunVerbsNeedAFlow(t *testing.T) {
	isolateCache(t)
	t.Chdir(t.TempDir())
	writeFlowDef(t, map[string]string{
		goModFile: "module d",
		"a.go":    "package main\n\n// Build builds.\nfunc Build() error { return nil }\n",
	})
	for _, verb := range []Verb{VerbRuns, VerbResume, VerbSend, VerbUndo} {
		var code int
		captureOutput(t, func() { code = run([]string{string(verb), "x"}) })
		if code != exitUsage {
			t.Errorf("%s: exit %d, want %d", verb, code, exitUsage)
		}
	}
}

// --debug on a run verb is refused: flowrun steps flows itself.
func TestRunVerbsRefuseDebug(t *testing.T) {
	isolateCache(t)
	t.Chdir(t.TempDir())
	writeFlowDef(t, map[string]string{
		goModFile: "module d",
		"a.go":    "package main\nimport \"github.com/ubgo/workflow\"\n\n// Deploy ships it.\nfunc Deploy(ctx workflow.Ctx, in string) (string, error) { return in, nil }\n",
	})
	var code int
	for _, args := range [][]string{
		{string(VerbResume), "x", debugFlag},
		{string(VerbResume), "x", debugFlag + "=30s"},
		{string(VerbTUI), "deploy", "prod", debugFlag},
	} {
		out := captureOutput(t, func() { code = run(args) })
		if code != exitUsage || !strings.Contains(out, "takes no") {
			t.Fatalf("%v: exit %d, %q", args, code, out)
		}
	}
}
