#!/usr/bin/env bash
# deploy-e2e.sh runs a real deploy to a throwaway server: a container with its
# own docker, reached over ssh. It deploys a first release, kills lath with
# SIGKILL while it waits for the second one to become healthy, resumes that run,
# checks that nothing before the kill was done again and that the site serves the
# second release, then undoes it.
#
# Usage: scripts/deploy-e2e.sh <lath checkout> <workflow checkout>
# It needs docker, ssh and git here, and the network once for its base images.
# Everything it makes is named lath-e2e-* or lives in a temporary folder, and is
# removed at the end.
set -euo pipefail
root="$(cd "$1" && pwd)"
wf="$(cd "$2" && pwd)"
tmp="$(mktemp -d)"
server="lath-e2e-$$"
fail() { echo "deploy-e2e: $*" >&2; exit 1; }
port() { docker port "$server" "$1/tcp" | head -1 | sed 's/.*://'; }
reg=$((20000 + $$ % 20000)) # one name for the registry, here and on the server
repo="127.0.0.1:$reg/shop"
cleanup() {
	docker rm -f -v "$server" >/dev/null 2>&1 || true
	docker images -q "$repo" | sort -u | xargs -r docker rmi -f >/dev/null 2>&1 || true
	docker rmi "$server" >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT

echo "== the server"
ssh-keygen -q -t ed25519 -N '' -f "$tmp/key"
mkdir "$tmp/server"
cp "$tmp/key.pub" "$tmp/server/"
cat > "$tmp/server/Dockerfile" <<'D'
FROM docker:29-dind
RUN apk add --no-cache openssh-server && ssh-keygen -A && mkdir -p /root/.ssh /sites && sed -i 's/^root:[^:]*:/root:*:/' /etc/shadow
COPY key.pub /root/.ssh/authorized_keys
RUN chmod 700 /root/.ssh && chmod 600 /root/.ssh/authorized_keys
D
docker build -q -t "$server" "$tmp/server" >/dev/null
docker run -d --privileged --name "$server" -e DOCKER_TLS_CERTDIR= --memory 2g \
	-p 127.0.0.1::22 -p 127.0.0.1::80 -p "127.0.0.1:$reg:$reg" "$server" >/dev/null
on() { docker exec -i "$server" "$@"; }
for _ in $(seq 60); do on docker info >/dev/null 2>&1 && break; sleep 1; done
on docker info >/dev/null 2>&1 || fail "docker did not start on the server"
on /usr/sbin/sshd
on docker network create web >/dev/null
on docker run -d --name registry -p "$reg:5000" registry:2 >/dev/null 2>&1
on sh -c 'printf "import /sites/*.caddy\n" > /Caddyfile'
on docker run -d --name caddy --network web -p 80:80 -v /sites:/sites -v /Caddyfile:/etc/caddy/Caddyfile caddy:2-alpine >/dev/null 2>&1

echo "== lath and the definition"
(cd "$root/cmd/lath" && go build -o "$tmp/lath" .)
proj="$tmp/proj"
def="$proj/.lath"
mkdir -p "$def"
cat > "$def/go.mod" <<MOD
module e2edeploy

go 1.24

require (
	github.com/ubgo/lath/actions v0.1.0
	github.com/ubgo/lath/flowrun v0.1.0
	github.com/ubgo/lath/kit v0.1.0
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
cat > "$def/deploy.go" <<'GO'
package main

import (
	"time"

	"github.com/ubgo/lath/actions/caddy"
	"github.com/ubgo/lath/actions/docker"
	"github.com/ubgo/lath/actions/git"
	_ "github.com/ubgo/lath/flowrun" // lath runs the flows through it
	"github.com/ubgo/lath/kit/ssh"
	"github.com/ubgo/workflow"
)

type DeployInput struct {
	Repo  string `json:"repo"`
	Port  int    `json:"port"`
	Key   string `json:"key"`
	Known string `json:"known"`
}

// Deploy is the deploy of the workflow design (11.8).
func Deploy(ctx workflow.Ctx, in DeployInput) (string, error) {
	host := ssh.Host{Addr: "127.0.0.1", User: "root", Port: in.Port, KeyFile: in.Key,
		Extra: []string{"-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile=" + in.Known}}
	commit, err := workflow.Do(ctx, "commit", git.ResolveCommit, git.Here)
	if err != nil {
		return "", err
	}
	built, err := workflow.Do(ctx, "build", docker.Build, docker.BuildInput{Repository: in.Repo, Tag: commit.Short, Context: "."})
	if err != nil {
		return "", err
	}
	image, err := workflow.Do(ctx, "push", docker.Push, docker.PushInput{Image: built.Image}, workflow.Retry(workflow.RetryPolicy{Attempts: 3}))
	if err != nil {
		return "", err
	}
	if _, err := workflow.Do(ctx, "migrate", docker.RunOnce, docker.RunOnceInput{Image: image, Cmd: []string{"echo", "migrated"}, On: host}); err != nil {
		return "", err
	}
	app, err := workflow.Do(ctx, "start", docker.Start, docker.StartInput{Image: image, Name: "shop", Network: "web", Port: 8080, On: host})
	if err != nil {
		return "", err
	}
	if _, err := workflow.Do(ctx, "healthy", docker.WaitHealthy, docker.HealthInput{App: app, Timeout: 2 * time.Minute}); err != nil {
		return "", err // the old version is still serving
	}
	if _, err := workflow.Do(ctx, "traffic", caddy.Route, caddy.RouteInput{Site: ":80", Upstream: app.Addr, Container: "caddy", SitesDir: "/sites", On: host}); err != nil {
		return "", err
	}
	_, err = workflow.Do(ctx, "stop-old", docker.StopPrevious, docker.StopInput{Keep: app})
	return app.Container, err
}
GO
(cd "$def" && GOWORK=off GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1) || fail "go mod tidy"
cd "$proj"
printf '.lath/runs/\n' > .gitignore
# The app takes ten seconds to come up, so lath waits in healthy#0.
cat > Dockerfile <<'D'
FROM busybox:1.37
COPY version /www/index.html
HEALTHCHECK --interval=1s --timeout=1s --retries=60 CMD wget -q -O- http://127.0.0.1:8080/ || exit 1
CMD ["sh", "-c", "sleep 10; exec httpd -f -p 8080 -h /www"]
D
git init -q .
commit() { echo "$1" > version; git add -A; git -c user.name=e2e -c user.email=e2e@example.invalid commit -qm "$1"; git rev-parse --short HEAD; }
export XDG_CACHE_HOME="$tmp/cache"
args=(--repo="$repo" --port="$(port 22)" --key="$tmp/key" --known="$tmp/known")
site() { curl -s -m 5 "http://127.0.0.1:$(port 80)/"; }
apps() { on docker ps -a --filter name=shop- --format '{{.Names}}' | sort | tr '\n' ' '; }
runid() { sed -n 's/^run \([^ ]*\) (.*/\1/p' "$1" | head -1; }
images() { on wget -q -O- "http://127.0.0.1:$reg/v2/shop/tags/list" 2>/dev/null || true; }

echo "== a rehearsal changes nothing"
v1=$(commit one)
"$tmp/lath" run deploy "${args[@]}" >"$tmp/dry" 2>&1 || fail "rehearsal: $(cat "$tmp/dry")"
[ -z "$(apps)$(images)" ] && [ -z "$(docker images -q "$repo")" ] || fail "the rehearsal left something: $(apps) $(images)"

echo "== the first release"
"$tmp/lath" run deploy "${args[@]}" --apply >"$tmp/one" 2>&1 || fail "first deploy: $(cat "$tmp/one")"
[ "$(site)" = one ] && [ "$(apps)" = "shop-$v1 " ] || fail "after the first deploy: site $(site), $(apps)"

echo "== the second one, killed while it waits"
v2=$(commit two)
setsid "$tmp/lath" run deploy "${args[@]}" --apply >"$tmp/two" 2>&1 &
pid=$!
for _ in $(seq 600); do grep -q 'shop-.* to \(work\|become\)\|waiting for shop-' "$tmp/two" && break; kill -0 $pid 2>/dev/null || break; sleep 0.1; done
kill -0 $pid 2>/dev/null || fail "lath ended before the kill: $(cat "$tmp/two")"
kill -KILL -- "-$pid"
wait $pid 2>/dev/null || true
[ "$(site)" = one ] || fail "during the kill the site served $(site)"
started=$(on docker inspect -f '{{.Id}} {{.State.StartedAt}}' "shop-$v2") || fail "the second release was not started before the kill"
id=$(runid "$tmp/two")
[ -n "$id" ] || fail "no run id: $(cat "$tmp/two")"
"$tmp/lath" runs > "$tmp/runs" 2>&1; cat "$tmp/runs"

echo "== resumed"
"$tmp/lath" resume "$id" >"$tmp/resume" 2>&1 || fail "resume: $(cat "$tmp/resume")"
cat "$tmp/resume"
! grep -qE 'building|pushing|running echo|starting' "$tmp/resume" || fail "the resume did a finished call again"
[ "$(on docker inspect -f '{{.Id}} {{.State.StartedAt}}' "shop-$v2")" = "$started" ] || fail "the resume started the container again"
[ "$(site)" = two ] && [ "$(apps)" = "shop-$v2 " ] || fail "after the resume: site $(site), $(apps)"

echo "== undone"
if "$tmp/lath" undo "$id" >"$tmp/refused" 2>&1; then fail "undo did not name the calls it cannot undo"; fi
grep -q 'push#0' "$tmp/refused" || fail "undo's refusal: $(cat "$tmp/refused")"
"$tmp/lath" undo "$id" --skip=push#0,migrate#0,stop-old#0 >"$tmp/undo" 2>&1 || fail "undo: $(cat "$tmp/undo")"
cat "$tmp/undo"
[ -z "$(apps)" ] || fail "undo left $(apps)"
! docker image inspect "$repo:$v2" >/dev/null 2>&1 || fail "undo left the image"
on grep -q "shop-$v1" /sites/:80.caddy || fail "undo did not put the site file back"
echo "deploy-e2e: ok"
