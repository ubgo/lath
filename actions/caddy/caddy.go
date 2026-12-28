// Package caddy holds the Caddy action a flow calls with workflow.Do: point a
// site at a release, through github.com/ubgo/lath/kit/caddy (write the site
// file, validate, reload; a bad file is put back before it can break other
// sites).
package caddy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ubgo/lath/action"
	caddykit "github.com/ubgo/lath/kit/caddy"
	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/remotefs"
	"github.com/ubgo/lath/kit/runner"
	"github.com/ubgo/lath/kit/ssh"

	"github.com/ubgo/lath/actions/internal/where"
)

// RouteInput is one site file for a Caddy that runs in a container and
// imports a directory of site files.
type RouteInput struct {
	// Site names the file: <SitesDir>/<Site>.caddy.
	Site string `json:"site"`
	// Content is the whole site block. Empty with Upstream set means
	// "<Site> { reverse_proxy <Upstream> }".
	Content string `json:"content,omitempty"`
	// Upstream is where the site sends requests, e.g. docker.App.Addr.
	Upstream string `json:"upstream,omitempty"`
	// Container is the container Caddy runs in.
	Container string `json:"container"`
	// SitesDir is the directory ON THE HOST that Caddy imports.
	SitesDir string `json:"sites_dir"`
	// ConfigPath is the Caddyfile inside the container; empty is
	// /etc/caddy/Caddyfile.
	ConfigPath string `json:"config_path,omitempty"`
	// On is the machine Caddy runs on; the zero Host is this machine.
	On ssh.Host `json:"on,omitzero"`
}

// Routed is what Route changed, so its undo can put it back.
type Routed struct {
	// Path is the site file.
	Path string `json:"path"`
	// Existed and Previous are the file as Route found it.
	Existed  bool   `json:"existed"`
	Previous string `json:"previous,omitempty"`
}

// content is the site block to write.
func (in RouteInput) content() string {
	if in.Content != "" || in.Upstream == "" {
		return in.Content
	}
	return in.Site + " {\n\treverse_proxy " + in.Upstream + "\n}\n"
}

func (in RouteInput) client(r runner.Runner) (caddykit.Client, error) {
	if in.Site == "" || in.Container == "" || in.SitesDir == "" {
		return caddykit.Client{}, fmt.Errorf("caddy.route: Site, Container and SitesDir are required")
	}
	if in.content() == "" {
		return caddykit.Client{}, fmt.Errorf("caddy.route: Content or Upstream is required")
	}
	// The site names its file in SitesDir and is written into the site
	// block as it is: it must not reach outside SitesDir or add config.
	if !siteName.MatchString(in.Site) || strings.Contains(in.Site, "..") {
		return caddykit.Client{}, fmt.Errorf("caddy.route: Site %q must be a host name or address (letters, digits, . - _ : * [ ]), not a path or config", in.Site)
	}
	if in.Content == "" && strings.ContainsAny(in.Upstream, " \t\r\n{}#") {
		return caddykit.Client{}, fmt.Errorf("caddy.route: Upstream %q must be one address, not config", in.Upstream)
	}
	return caddykit.Client{Container: in.Container, SitesDir: in.SitesDir, ConfigPath: in.ConfigPath, Where: r}, nil
}

// Route writes the site file and reloads Caddy, leaving it serving the new
// configuration or the old one, never a broken one. Writing the same content
// again only validates and reloads.
//
// Its undo puts the file back as Route found it (or removes it when there was
// none), then validates and reloads. One limit: when a crash comes after the
// write and Route runs again, it finds its own content, so the undo of that
// run keeps the new site.
var Route = action.New("caddy.route", func(ctx context.Context, in RouteInput) (Routed, error) {
	return route(ctx, where.On(in.On), in)
}).WithDryRun(func(ctx context.Context, in RouteInput) (Routed, error) {
	c, err := in.client(where.On(in.On))
	if err != nil {
		return Routed{}, err
	}
	action.Logf(ctx, "would write %s %s, validate and reload caddy in %s:\n%s", c.SitePath(in.Site), where.On(in.On).Describe(), in.Container, in.content())
	return Routed{Path: c.SitePath(in.Site)}, nil
}).WithUndo(func(ctx context.Context, in RouteInput, out Routed) error {
	return unroute(ctx, where.On(in.On), in, out)
})

func route(ctx context.Context, r runner.Runner, in RouteInput) (Routed, error) {
	c, err := in.client(r)
	if err != nil {
		return Routed{}, err
	}
	out := Routed{Path: c.SitePath(in.Site)}
	out.Existed, err = remotefs.Exists(ctx, r, out.Path)
	if err != nil {
		return Routed{}, fmt.Errorf("caddy.route: %w", err)
	}
	if out.Existed {
		b, err := remotefs.ReadFile(ctx, r, out.Path)
		if err != nil {
			return Routed{}, fmt.Errorf("caddy.route: %w", err)
		}
		out.Previous = string(b)
	}
	action.Logf(ctx, "routing %s %s", in.Site, r.Describe())
	if err := c.EnsureSite(ctx, in.Site, in.content()); err != nil {
		return Routed{}, fmt.Errorf("caddy.route: %w", err)
	}
	return out, nil
}

// siteName is what Route accepts as a site: a host name or an address.
var siteName = regexp.MustCompile(`^[A-Za-z0-9._:*\[\]-]+$`)

// ErrChanged: the site file no longer holds what this run wrote, so a later
// deploy owns it and the undo leaves it alone.
var ErrChanged = errors.New("caddy.route: the site file changed since this run")

type changed struct{ path string }

func (c changed) Error() string {
	return fmt.Sprintf("%v: %s; a later deploy may own it, so it was left as it is (check it by hand, then name this call with --skip)", ErrChanged, c.path)
}
func (c changed) Unwrap() error   { return ErrChanged }
func (c changed) Permanent() bool { return true }

func unroute(ctx context.Context, r runner.Runner, in RouteInput, out Routed) error {
	c, err := in.client(r)
	if err != nil {
		return err
	}
	// Put back only what this run wrote: a file that holds something else
	// was changed since, by a later deploy or a person.
	now, err := remotefs.Exists(ctx, r, out.Path)
	if err != nil {
		return fmt.Errorf("caddy.route undo: %w", err)
	}
	if now {
		b, err := remotefs.ReadFile(ctx, r, out.Path)
		if err != nil {
			return fmt.Errorf("caddy.route undo: %w", err)
		}
		switch string(b) {
		case in.content():
		case out.Previous:
			if out.Existed {
				// Put back by an undo a crash cut off, maybe before the
				// reload: writing the same content only validates and reloads.
				return c.EnsureSite(ctx, in.Site, out.Previous)
			}
			return changed{out.Path}
		default:
			return changed{out.Path}
		}
	} else if !out.Existed {
		// Removed by an undo a crash cut off, maybe before the reload.
		if err := c.Validate(ctx); err != nil {
			return err
		}
		return c.Reload(ctx)
	} else {
		return changed{out.Path}
	}
	if out.Existed {
		action.Logf(ctx, "restoring the previous %s", out.Path)
		return c.EnsureSite(ctx, in.Site, out.Previous)
	}
	action.Logf(ctx, "removing %s", out.Path)
	res, err := r.Run(ctx, "rm", []string{"-f", out.Path}, proc.Capture())
	if err := runner.Check("rm "+out.Path, r, res, err); err != nil {
		return err
	}
	if err := c.Validate(ctx); err != nil {
		return err
	}
	return c.Reload(ctx)
}
