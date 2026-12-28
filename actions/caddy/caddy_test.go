package caddy

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/lath/kit/runner"
)

func in() RouteInput {
	return RouteInput{Site: "shop", Content: "shop.test {\n\treverse_proxy shop-new:8080\n}\n", Container: "caddy", SitesDir: "/srv/sites"}
}

func TestRouteRecordsTheFileItReplaced(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{
		{Match: "base64 <", Stdout: "b2xkCg==\n"}, // "old\n"
	}}
	out, err := route(context.Background(), f, in())
	if err != nil {
		t.Fatal(err)
	}
	if !out.Existed || out.Previous != "old\n" || out.Path != "/srv/sites/shop.caddy" {
		t.Fatalf("routed = %+v", out)
	}
	if !f.Ran("caddy reload") {
		t.Fatalf("commands = %v", f.Commands())
	}
}

// holding scripts a site file that holds text.
func holding(text string) runner.Scripted {
	return runner.Scripted{Match: "base64 <", Stdout: base64.StdEncoding.EncodeToString([]byte(text)) + "\n"}
}

func TestRouteUndoRestoresOrRemoves(t *testing.T) {
	f := &runner.Fake{Reply: []runner.Scripted{holding(in().content())}}
	if err := unroute(context.Background(), f, in(), Routed{Path: "/srv/sites/shop.caddy"}); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(f.Commands(), "\n")
	if !strings.Contains(cmds, "rm -f /srv/sites/shop.caddy") || !strings.Contains(cmds, "caddy validate") || !strings.Contains(cmds, "caddy reload") {
		t.Fatalf("undo of a new site: %v", f.Commands())
	}
	f = &runner.Fake{Reply: []runner.Scripted{holding(in().content())}}
	if err := unroute(context.Background(), f, in(), Routed{Path: "/srv/sites/shop.caddy", Existed: true, Previous: "old\n"}); err != nil {
		t.Fatal(err)
	}
	if f.Ran("rm -f /srv/sites/shop.caddy") || !f.Ran("caddy reload") {
		t.Fatalf("undo of a replaced site: %v", f.Commands())
	}
}

// A later deploy rewrote the site file: undo of the older run leaves it.
func TestRouteUndoLeavesAFileChangedSince(t *testing.T) {
	for _, out := range []Routed{
		{Path: "/srv/sites/shop.caddy"},
		{Path: "/srv/sites/shop.caddy", Existed: true, Previous: "old\n"},
	} {
		f := &runner.Fake{Reply: []runner.Scripted{holding("shop.test {\n\treverse_proxy shop-later:8080\n}\n")}}
		err := unroute(context.Background(), f, in(), out)
		if !errors.Is(err, ErrChanged) {
			t.Fatalf("undo over a changed file: %v", err)
		}
		if f.Ran("rm -f") || f.Ran("caddy reload") || f.Ran("base64 -d") {
			t.Fatalf("undo touched a changed file: %v", f.Commands())
		}
	}
	// Gone while this run had made it new: an undo a crash cut off already
	// removed it.
	f := &runner.Fake{Reply: []runner.Scripted{{Match: "test -e", Exit: 1}}}
	if err := unroute(context.Background(), f, in(), Routed{Path: "/srv/sites/shop.caddy"}); err != nil || f.Ran("rm -f") || !f.Ran("caddy reload") {
		t.Fatalf("undo of a removed file must still reload: %v, %v", err, f.Commands())
	}
	// Put back already: it reloads again, in case the cut came before that.
	f = &runner.Fake{Reply: []runner.Scripted{holding("old\n")}}
	if err := unroute(context.Background(), f, in(), Routed{Path: "/srv/sites/shop.caddy", Existed: true, Previous: "old\n"}); err != nil || !f.Ran("caddy reload") {
		t.Fatalf("undo of a file put back must still reload: %v, %v", err, f.Commands())
	}
	// Gone while it had replaced one: someone removed it since.
	f = &runner.Fake{Reply: []runner.Scripted{{Match: "test -e", Exit: 1}}}
	if err := unroute(context.Background(), f, in(), Routed{Path: "/srv/sites/shop.caddy", Existed: true, Previous: "old\n"}); !errors.Is(err, ErrChanged) {
		t.Fatalf("undo of a file removed since: %v", err)
	}
}

func TestRouteRefusesConfigInSiteOrUpstream(t *testing.T) {
	for _, site := range []string{"a b", "a{", "a\nb", "a#b"} {
		r := in()
		r.Site = site
		if _, err := route(context.Background(), &runner.Fake{}, r); err == nil {
			t.Fatalf("site %q was accepted", site)
		}
	}
	r := RouteInput{Site: "shop.test", Upstream: "x:1 }\nadmin :2019", Container: "caddy", SitesDir: "/srv/sites"}
	if _, err := route(context.Background(), &runner.Fake{}, r); err == nil {
		t.Fatal("an upstream carrying config was accepted")
	}
	for _, site := range []string{"shop.test", ":8081", "*.shop.test", "[::1]:80", "shop_1"} {
		r := in()
		r.Site = site
		if _, err := in().client(&runner.Fake{}); err != nil {
			t.Fatalf("site %q refused: %v", site, err)
		}
		if _, err := r.client(&runner.Fake{}); err != nil {
			t.Fatalf("site %q refused: %v", site, err)
		}
	}
}

func TestRouteRefusesMissingFields(t *testing.T) {
	r := in()
	r.SitesDir = ""
	if _, err := route(context.Background(), &runner.Fake{}, r); err == nil {
		t.Fatal("a route without SitesDir was accepted")
	}
}

func TestRouteDryRunRunsNothing(t *testing.T) {
	if _, err := Route.DryRun(context.Background(), in()); err != nil {
		t.Fatal(err)
	}
}

func TestRouteWritesAProxyForAnUpstream(t *testing.T) {
	r := RouteInput{Site: "shop.test", Upstream: "shop-a:8080", Container: "caddy", SitesDir: "/srv/sites"}
	if got := r.content(); got != "shop.test {\n\treverse_proxy shop-a:8080\n}\n" {
		t.Fatalf("content = %q", got)
	}
	r.Upstream = ""
	if _, err := route(context.Background(), &runner.Fake{}, r); err == nil {
		t.Fatal("a route with nothing to write was accepted")
	}
}

func TestRouteRefusesASiteThatIsAPath(t *testing.T) {
	for _, site := range []string{"../etc/x", "a/b", `a\b`, ".."} {
		r := in()
		r.Site = site
		f := &runner.Fake{}
		if _, err := route(context.Background(), f, r); err == nil {
			t.Fatalf("site %q was accepted", site)
		}
		if len(f.Commands()) != 0 {
			t.Fatalf("site %q ran %v", site, f.Commands())
		}
	}
}
