package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gitkit "github.com/ubgo/lath/kit/git"
)

// gitIn runs git in dir with a fixed identity, failing the test on error.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestResolveCommit reads HEAD of a real repository: the full commit and its
// first ShortLength characters, and it only reads, so a rehearsal runs it.
func TestResolveCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "f")
	gitIn(t, dir, "commit", "-qm", "one")
	head := gitIn(t, dir, "rev-parse", "HEAD")

	got, err := ResolveCommit.Run(context.Background(), Repo{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if got.SHA != head || got.Short != head[:ShortLength] {
		t.Fatalf("got %+v, want %s and %s", got, head, head[:ShortLength])
	}
	if !ResolveCommit.ReadOnly() || !ResolveCommit.CanDryRun() {
		t.Fatal("ResolveCommit must be read-only, so a rehearsal can name the image it would build")
	}
	// Not a repository is not a dirty tree: no "commit or stash" advice,
	// and not marked final.
	var p interface{ Permanent() bool }
	if _, err := ResolveCommit.Run(context.Background(), Repo{Dir: t.TempDir()}); err == nil || errors.Is(err, gitkit.ErrDirty) || errors.As(err, &p) {
		t.Fatalf("a folder that is not a repository: %v", err)
	}
	// Uncommitted changes are refused, for good, unless allowed.
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ResolveCommit.Run(context.Background(), Repo{Dir: dir})
	if !errors.Is(err, gitkit.ErrDirty) || !errors.As(err, &p) || !p.Permanent() {
		t.Fatalf("a dirty tree: %v", err)
	}
	if got, err := ResolveCommit.Run(context.Background(), Repo{Dir: dir, AllowDirty: true}); err != nil || got.SHA != head {
		t.Fatalf("AllowDirty: %+v, %v", got, err)
	}
}
