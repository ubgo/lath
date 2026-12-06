// Package sshagent runs a private ssh-agent for one job, on whichever machine
// a Runner points at, so a key can be used without ever being written to a
// file.
//
// The case it exists for: a deploy that must ssh with a key kept in a password
// manager. Writing the key to a temporary file means a window where it sits on
// disk, a cleanup that a crash skips, and a mode that must be right first time.
// An agent holds the key in memory only, and ssh talks to it through a socket.
//
// The agent is private to the job: its own socket, its own process, only the
// keys this job added, and stopped when the job ends. It is never the user's
// own agent, so nothing the job does can leak into, or borrow from, a login
// session.
//
// The agent runs where the Runner points. With runner.Remote that is the far
// machine, which is the point of AddFrom: a key held in a password manager on
// a build host goes straight from that password manager into an agent on the
// same host, and never crosses the connection to the machine running lath.
//
// Needs ssh-agent and ssh-add (OpenSSH) and a POSIX sh where the agent runs.
package sshagent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/runner"
	"github.com/ubgo/lath/kit/ssh"
)

// Agent is a running private ssh-agent. Stop must be called; a deferred Stop
// is the intended shape.
type Agent struct {
	where   runner.Runner
	socket  string
	pid     int
	stopped bool
}

type config struct {
	lifetime time.Duration
}

// Option configures Start.
type Option func(*config)

// KeyLifetime makes the agent forget every key d after it was added
// (ssh-agent -t).
//
// A backstop, not the cleanup: Stop is what removes the keys. It is for the
// run that never reaches Stop, a killed process or a dropped connection,
// which would otherwise leave a loaded key in a stray agent indefinitely. Set
// it comfortably longer than the job.
func KeyLifetime(d time.Duration) Option { return func(c *config) { c.lifetime = d } }

// agentPID reads the process id from ssh-agent's -s (Bourne shell) output.
var agentPID = regexp.MustCompile(`SSH_AGENT_PID=(\d+);`)

// Start runs a new ssh-agent where r points, listening on socket.
//
// socket is a path that must not exist yet, in a directory that does and that
// only this user can enter: anyone who can reach the socket can use the keys
// in it. Unix sockets cap a path at about a hundred bytes, so keep it short.
//
// The agent detaches and outlives the command that started it, which is what
// lets several later commands, each its own ssh connection, share it.
func Start(ctx context.Context, r runner.Runner, socket string, opts ...Option) (*Agent, error) {
	if socket == "" {
		return nil, errors.New("sshagent: Start needs a socket path")
	}
	c := config{}
	for _, o := range opts {
		o(&c)
	}
	where := runner.OrLocal(r)
	args := []string{"-s", "-a", socket}
	if c.lifetime > 0 {
		secs := int64(c.lifetime / time.Second)
		if c.lifetime%time.Second != 0 {
			secs++
		}
		args = append(args, "-t", strconv.FormatInt(secs, 10))
	}
	res, err := where.Run(ctx, "ssh-agent", args, proc.Capture())
	if err := runner.Check("sshagent: starting ssh-agent", where, res, err); err != nil {
		return nil, err
	}
	m := agentPID.FindSubmatch(res.Stdout)
	if m == nil {
		return nil, fmt.Errorf("sshagent: ssh-agent %s printed no SSH_AGENT_PID", where.Describe())
	}
	pid, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return nil, fmt.Errorf("sshagent: ssh-agent %s: %w", where.Describe(), err)
	}
	return &Agent{where: where, socket: socket, pid: pid}, nil
}

// Socket is the agent's socket path, on the machine it runs on.
func (a *Agent) Socket() string { return a.socket }

// PID is the agent's process id, on the machine it runs on.
func (a *Agent) PID() int { return a.pid }

// Where is the machine the agent runs on.
func (a *Agent) Where() runner.Runner { return a.where }

// addScript pipes a command's output into ssh-add, on the agent's machine.
//
// $1 is the socket, the rest is the command. Only the armoured block between
// the first BEGIN and END lines is passed on: a private key file is exactly
// that block, and a password manager entry usually carries more (metadata
// lines, a comment), which ssh-add may or may not tolerate depending on its
// version. The key travels through a pipe only: never a file, never argv.
const addScript = `sock=$1; shift
"$@" | sed -n '/^-----BEGIN /,/^-----END /p' | SSH_AUTH_SOCK=$sock ssh-add -q -`

// AddFrom runs name with args where the agent runs, and adds the private key
// it prints to the agent.
//
// The key never reaches this process: the command and ssh-add are joined by a
// pipe on the agent's machine. That is the difference from reading the key
// here and sending it, and why the command is named rather than its output
// passed in. With a remote agent, a key that only ever lived on that machine
// stays there.
//
// A typical command is a password manager's show, e.g. AddFrom(ctx, "pass",
// "show", "deploy/key"). The command's output may carry lines around the key;
// only the armoured block is used. The command must not prompt: a password
// manager that needs unlocking fails here rather than waiting.
func (a *Agent) AddFrom(ctx context.Context, name string, args ...string) error {
	if name == "" {
		return errors.New("sshagent: AddFrom needs a command")
	}
	cmd := append([]string{"-c", addScript, "sh", a.socket, name}, args...)
	res, err := a.where.Run(ctx, "sh", cmd, proc.Capture())
	return runner.Check("sshagent: adding a key from "+name, a.where, res, err)
}

// Fingerprints lists the keys the agent holds, as ssh-add -l prints them: bits,
// fingerprint, comment and type. Public information, safe to log, and the way
// to show which key a job is about to use without showing the key.
func (a *Agent) Fingerprints(ctx context.Context) ([]string, error) {
	res, err := a.where.Run(ctx, "env", []string{"SSH_AUTH_SOCK=" + a.socket, "ssh-add", "-l"}, proc.Capture())
	if err != nil {
		return nil, fmt.Errorf("sshagent: listing keys %s: %w", a.where.Describe(), err)
	}
	// ssh-add -l exits 1 for an agent with no keys, which is an answer here,
	// not a failure.
	if res.ExitCode == 1 && strings.Contains(string(res.Stdout), "no identities") {
		return nil, nil
	}
	if err := runner.Check("sshagent: listing keys", a.where, res, nil); err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// Host returns h set up to authenticate with this agent's keys and no others.
//
// Only meaningful for an ssh run on the agent's own machine, a jump from the
// build host to a deploy target, say: the socket is a path there.
//
// Three settings make "no others" true, and each closes a different door:
//
//   - IdentityAgent points ssh at this agent rather than SSH_AUTH_SOCK, so the
//     user's own agent is never consulted.
//   - IdentityFile=none stops ssh trying its default key files.
//   - -F none skips ssh's configuration files. An IdentityFile there is
//     ADDITIVE, so a `Host *` block naming a key would be offered alongside
//     this one no matter what the command line says. The cost is that the
//     host must be spelled out in full (Addr, User, Port), not as an alias
//     from ~/.ssh/config.
//
// IdentitiesOnly is deliberately not the lever: with it set, ssh drops agent
// keys that no IdentityFile names, so it would refuse this agent's key unless
// its public half were also written to a file, and it still would not stop a
// configured IdentityFile from being offered.
//
// The returned Host keeps h's own Extra after these, so a caller can add
// UserKnownHostsFile and the like.
func (a *Agent) Host(h ssh.Host) ssh.Host {
	extra := []string{"-F", "none", "-o", "IdentityAgent=" + a.socket, "-o", "IdentityFile=none"}
	h.Extra = append(extra, h.Extra...)
	return h
}

// Stop ends the agent and with it every key it held. Safe to call more than
// once.
func (a *Agent) Stop(ctx context.Context) error {
	if a == nil || a.stopped {
		return nil
	}
	a.stopped = true
	res, err := a.where.Run(ctx, "env",
		[]string{"SSH_AGENT_PID=" + strconv.Itoa(a.pid), "SSH_AUTH_SOCK=" + a.socket, "ssh-agent", "-k"},
		proc.Capture())
	return runner.Check("sshagent: stopping ssh-agent", a.where, res, err)
}
