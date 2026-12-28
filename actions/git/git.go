// Package git holds the git actions a flow calls with workflow.Do.
package git

import (
	"context"
	"errors"
	"fmt"

	"github.com/ubgo/lath/action"
	gitkit "github.com/ubgo/lath/kit/git"
)

// Repo is a working tree on this machine.
type Repo struct {
	// Dir is the working tree; "." is the directory lath runs in.
	Dir string `json:"dir"`
	// AllowDirty resolves the commit even with uncommitted changes. Off by
	// default: an image tagged with a commit must hold that commit's code,
	// and a rebuilt image under the same tag would leave the container of
	// the earlier build serving.
	AllowDirty bool `json:"allow_dirty,omitempty"`
}

// Here is the repository lath runs in.
var Here = Repo{Dir: "."}

// Commit is a resolved commit.
type Commit struct {
	SHA   string `json:"sha"`   // the full commit, for labels and records
	Short string `json:"short"` // the abbreviated one, for image tags
}

// ShortLength is how many hex digits Short has. Fixed rather than git's own
// choice, which grows with the repository, so a tag does not change length
// the day the repository passes a size.
const ShortLength = 7

// ResolveCommit reads the commit HEAD points at, refusing a tree with
// uncommitted changes unless Repo.AllowDirty. It only reads, so a dry run
// resolves it for real: the rehearsal shows the tags a real run would use,
// and refuses a dirty tree the same way.
var ResolveCommit = action.Read("git.resolve-commit", resolve)

func resolve(ctx context.Context, r Repo) (Commit, error) {
	dir := r.Dir
	if dir == "" {
		dir = "."
	}
	c := gitkit.On(nil, dir)
	if !r.AllowDirty {
		if err := c.RequireClean(ctx); err != nil {
			if !errors.Is(err, gitkit.ErrDirty) {
				// No git, not a repository, a killed status: not a dirty tree.
				return Commit{}, fmt.Errorf("git.resolve-commit: %w", err)
			}
			return Commit{}, dirty{fmt.Errorf("git.resolve-commit: commit or stash first (or set AllowDirty): %w", err)}
		}
	}
	sha, err := c.Revision(ctx)
	if err != nil {
		return Commit{}, fmt.Errorf("git.resolve-commit: %w", err)
	}
	short, err := c.ShortCommit(ctx, ShortLength)
	if err != nil {
		return Commit{}, fmt.Errorf("git.resolve-commit: %w", err)
	}
	return Commit{SHA: sha, Short: short}, nil
}

// dirty is a tree with uncommitted changes: retrying will not clean it.
type dirty struct{ error }

func (d dirty) Unwrap() error { return d.error }

// Permanent tells workflow not to retry it.
func (dirty) Permanent() bool { return true }
