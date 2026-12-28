package caddy

import (
	"context"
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

func TestRouteUndoRestoresOrRemoves(t *testing.T) {
	f := &runner.Fake{}
	if err := unroute(context.Background(), f, in(), Routed{Path: "/srv/sites/shop.caddy"}); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(f.Commands(), "\n")
	if !strings.Contains(cmds, "rm -f /srv/sites/shop.caddy") || !strings.Contains(cmds, "caddy validate") || !strings.Contains(cmds, "caddy reload") {
		t.Fatalf("undo of a new site: %v", f.Commands())
	}
	f = &runner.Fake{}
	if err := unroute(context.Background(), f, in(), Routed{Path: "/srv/sites/shop.caddy", Existed: true, Previous: "old\n"}); err != nil {
		t.Fatal(err)
	}
	if f.Ran("rm -f /srv/sites/shop.caddy") || !f.Ran("caddy reload") {
		t.Fatalf("undo of a replaced site: %v", f.Commands())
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
