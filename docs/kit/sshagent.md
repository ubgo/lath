# kit/sshagent

A private ssh-agent for one job, on whichever machine a `Runner` points at, so a key can be used without ever being written to a file.

```go
import "github.com/ubgo/lath/kit/sshagent"
```

Needs OpenSSH's `ssh-agent` and `ssh-add`, `sed`, and a POSIX `sh` where the agent runs. Not on Windows, whose `ssh-agent` is a service that does not take `-a`.

## Why it exists

A deploy that must ssh with a key kept in a password manager. Writing the key to a temporary file means a window where it sits on disk, a cleanup that a crash skips, and a mode that must be right first time. An agent holds the key in memory only, and ssh reaches it through a socket.

The agent is **private to the job**: its own socket, its own process, only the keys the job added, stopped when the job ends. It is never the user's own agent, so nothing the job does leaks into, or borrows from, a login session.

## API

```go
func Start(ctx context.Context, r runner.Runner, socket string, opts ...Option) (*Agent, error)
func KeyLifetime(d time.Duration) Option   // ssh-agent -t: a backstop if Stop is never reached

func (a *Agent) AddFrom(ctx context.Context, name string, args ...string) error
func (a *Agent) Fingerprints(ctx context.Context) ([]string, error)
func (a *Agent) Host(h ssh.Host) ssh.Host
func (a *Agent) Stop(ctx context.Context) error
func (a *Agent) Socket() string
func (a *Agent) PID() int
func (a *Agent) Where() runner.Runner
```

## The shape: a key that never leaves the machine it lives on

The agent runs where the `Runner` points. With `runner.Remote` that is the far machine, and `AddFrom` runs a command THERE and pipes its output into `ssh-add` there. A key held in a password manager on a build host goes from that password manager into an agent on the same host, and never crosses the connection to the machine running lath.

```go
build := runner.Remote{Host: ssh.Host{Addr: "build-1.example.com", User: "ci"}}

agent, err := sshagent.Start(ctx, build, "/run/acme/job-17/agent.sock",
    sshagent.KeyLifetime(time.Hour))
if err != nil {
    return err
}
defer agent.Stop(ctx)

// `pass show deploy/key` runs on build-1; its output goes straight into ssh-add.
if err := agent.AddFrom(ctx, "pass", "show", "deploy/key"); err != nil {
    return err
}
keys, _ := agent.Fingerprints(ctx) // "256 SHA256:… acme-deploy (ED25519)": safe to log

// From build-1, reach the deploy target with that key and no other.
target := agent.Host(ssh.Host{Addr: "10.0.0.5", User: "deploy",
    Extra: []string{"-o", "UserKnownHostsFile=/run/acme/job-17/known_hosts"}})
_, err = build.Run(ctx, "ssh", append(target.Args(), "release-1a2b3c4"), proc.Capture())
```

The output of the command may carry lines around the key, the metadata a password manager keeps with an entry: only the armoured block between the first `-----BEGIN` and `-----END` lines is passed to `ssh-add`. The command must not prompt; a password manager that needs unlocking fails rather than waits.

## Host: this agent's keys and no others

`Host` returns the host with three settings in front of its own `Extra`, and each closes a different door:

| Setting | Closes |
|---|---|
| `IdentityAgent=<socket>` | the user's own agent (`SSH_AUTH_SOCK`) |
| `IdentityFile=none` | ssh's default key files |
| `-F none` | ssh's configuration files: an `IdentityFile` there is **additive**, so a `Host *` block naming a key would be offered alongside, whatever the command line says |

The cost of `-F none` is that the host must be spelled out (`Addr`, `User`, `Port`), not named by an alias from `~/.ssh/config`.

⚠️ `IdentitiesOnly=yes` is not the lever, though it looks like one. With it set, ssh drops agent keys that no `IdentityFile` names, so it refuses the agent's key unless its public half is also written to a file, and it still does not stop a configured `IdentityFile` from being offered.

## Gotchas

**The socket path is a path on the agent's machine**, and `Host` only makes sense for an ssh run on that same machine. To use the key from the machine running lath, start the agent with `runner.Local{}`.

**Keep the socket path short.** Unix sockets cap a path near a hundred bytes; the per-test temporary folder on macOS alone is longer.

**The socket's directory must be private.** Anyone who can reach the socket can use the keys in it. A fresh directory with mode `0700` is the intended home.

**`Stop` is the cleanup; `KeyLifetime` is the backstop.** A killed process or a dropped connection never reaches `Stop` and leaves the agent running; with a lifetime set, its keys are gone after that long regardless.
