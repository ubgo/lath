// Package git holds the git actions a flow calls with workflow.Do.
package git

import (
	"context"
	"fmt"

	"github.com/ubgo/lath/action"
	gitkit "github.com/ubgo/lath/kit/git"
)

// Repo is a working tree on this machine.
type Repo struct {
	// Dir is the working tree; "." is the directory lath runs in.
	Dir string `json:"dir"`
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

// ResolveCommit reads the commit HEAD points at. It only reads, so a dry run
// resolves it for real and the rehearsal shows the tags a real run would use.
var ResolveCommit = action.Read("git.resolve-commit", resolve)

func resolve(ctx context.Context, r Repo) (Commit, error) {
	dir := r.Dir
	if dir == "" {
		dir = "."
	}
	c := gitkit.On(nil, dir)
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
