package sshagent_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/lath/kit/proc"
	"github.com/ubgo/lath/kit/runner"
	"github.com/ubgo/lath/kit/ssh"
	"github.com/ubgo/lath/kit/sshagent"
)

// needOpenSSH skips where a real agent cannot run. Windows ships OpenSSH, but
// its ssh-agent is a service that does not take -a.
func needOpenSSH(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("ssh-agent -a is not available on windows")
	}
	for _, p := range []string{"ssh-agent", "ssh-add", "ssh-keygen", "sed"} {
		if !proc.Exists(p) {
			t.Skipf("%s is needed", p)
		}
	}
	// Not t.TempDir: a unix socket path is capped near 100 bytes, and the
	// test temp folder on macOS alone is longer than that.
	dir, err := os.MkdirTemp("/tmp", "sa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestAgentHoldsAKeyFromACommand(t *testing.T) {
	dir := needOpenSSH(t)
	ctx := context.Background()
	key := filepath.Join(dir, "k")
	if _, err := proc.Output(ctx, "ssh-keygen", []string{"-q", "-t", "ed25519", "-N", "", "-C", "acme-deploy", "-f", key}); err != nil {
		t.Fatal(err)
	}
	// A password manager entry: the key, then metadata lines after it.
	entry := filepath.Join(dir, "entry")
	raw, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, append(append([]byte("note: leading line\n"), raw...), []byte("user: deploy\nurl: example.com\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	agent, err := sshagent.Start(ctx, runner.Local{}, filepath.Join(dir, "agent.sock"), sshagent.KeyLifetime(time.Minute))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = agent.Stop(ctx) }()
	if agent.PID() <= 0 || agent.Socket() != filepath.Join(dir, "agent.sock") {
		t.Fatalf("unexpected agent: pid %d socket %s", agent.PID(), agent.Socket())
	}

	none, err := agent.Fingerprints(ctx)
	if err != nil || len(none) != 0 {
		t.Fatalf("a new agent holds nothing: %v %v", none, err)
	}
	if err := agent.AddFrom(ctx, "cat", entry); err != nil {
		t.Fatalf("AddFrom: %v", err)
	}
	keys, err := agent.Fingerprints(ctx)
	if err != nil {
		t.Fatalf("Fingerprints: %v", err)
	}
	if len(keys) != 1 || !strings.Contains(keys[0], "acme-deploy") || !strings.Contains(keys[0], "SHA256:") {
		t.Fatalf("want the one added key, got %v", keys)
	}

	if err := agent.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := agent.Stop(ctx); err != nil {
		t.Fatalf("a second Stop is a no-op: %v", err)
	}
	if _, err := os.Stat(agent.Socket()); !os.IsNotExist(err) {
		t.Fatalf("the socket should be gone with the agent: %v", err)
	}
}

func TestAddFromFailsOnSomethingThatIsNotAKey(t *testing.T) {
	dir := needOpenSSH(t)
	ctx := context.Background()
	agent, err := sshagent.Start(ctx, runner.Local{}, filepath.Join(dir, "agent.sock"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = agent.Stop(ctx) }()
	if err := agent.AddFrom(ctx, "echo", "not a key"); err == nil {
		t.Fatal("AddFrom of a non-key must fail")
	}
	if err := agent.AddFrom(ctx, ""); err == nil {
		t.Fatal("AddFrom with no command must fail")
	}
}

func TestStartBuildsTheCommandAndReadsThePID(t *testing.T) {
	fake := &runner.Fake{Reply: []runner.Scripted{{
		Match:  "ssh-agent",
		Stdout: "SSH_AUTH_SOCK=/run/acme/a.sock; export SSH_AUTH_SOCK;\nSSH_AGENT_PID=4242; export SSH_AGENT_PID;\necho Agent pid 4242;\n",
	}}}
	agent, err := sshagent.Start(context.Background(), fake, "/run/acme/a.sock", sshagent.KeyLifetime(90*time.Second+time.Millisecond))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if agent.PID() != 4242 || agent.Where() != runner.Runner(fake) {
		t.Fatalf("unexpected agent: %d %v", agent.PID(), agent.Where())
	}
	if got := fake.Commands()[0]; got != "ssh-agent -s -a /run/acme/a.sock -t 91" {
		t.Fatalf("unexpected command: %s", got)
	}

	if err := agent.AddFrom(context.Background(), "pass", "show", "deploy/key"); err != nil {
		t.Fatalf("AddFrom: %v", err)
	}
	add := fake.Commands()[1]
	if !strings.HasPrefix(add, "sh -c ") || !strings.HasSuffix(add, " sh /run/acme/a.sock pass show deploy/key") {
		t.Fatalf("the key command must be run beside ssh-add, not here: %s", add)
	}

	if err := agent.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := fake.Commands()[2]; got != "env SSH_AGENT_PID=4242 SSH_AUTH_SOCK=/run/acme/a.sock ssh-agent -k" {
		t.Fatalf("unexpected stop: %s", got)
	}
}

func TestStartRefusesWhatItCannotUse(t *testing.T) {
	if _, err := sshagent.Start(context.Background(), &runner.Fake{}, ""); err == nil {
		t.Fatal("an empty socket must be refused")
	}
	if _, err := sshagent.Start(context.Background(), &runner.Fake{}, "/x.sock"); err == nil || !strings.Contains(err.Error(), "SSH_AGENT_PID") {
		t.Fatalf("output without a pid must be refused, got %v", err)
	}
	failing := &runner.Fake{Reply: []runner.Scripted{{Match: "ssh-agent", Stderr: "bind: Address already in use", Exit: 1}}}
	if _, err := sshagent.Start(context.Background(), failing, "/x.sock"); err == nil || !strings.Contains(err.Error(), "Address already in use") {
		t.Fatalf("a failed start must quote ssh-agent, got %v", err)
	}
}

func TestFingerprintsOfAnEmptyAgent(t *testing.T) {
	fake := &runner.Fake{Reply: []runner.Scripted{
		{Match: "ssh-agent -s", Stdout: "SSH_AGENT_PID=7;"},
		{Match: "ssh-add -l", Stdout: "The agent has no identities.\n", Exit: 1},
	}}
	agent, err := sshagent.Start(context.Background(), fake, "/x.sock")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := agent.Fingerprints(context.Background())
	if err != nil || keys != nil {
		t.Fatalf("an empty agent is an answer: %v %v", keys, err)
	}
	broken := &runner.Fake{Reply: []runner.Scripted{
		{Match: "ssh-agent -s", Stdout: "SSH_AGENT_PID=7;"},
		{Match: "ssh-add -l", Stderr: "Could not open a connection to your authentication agent.", Exit: 2},
	}}
	agent, err = sshagent.Start(context.Background(), broken, "/x.sock")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Fingerprints(context.Background()); err == nil {
		t.Fatal("an unreachable agent is an error")
	}
}

func TestHostOffersOnlyTheAgentsKeys(t *testing.T) {
	fake := &runner.Fake{Reply: []runner.Scripted{{Match: "ssh-agent", Stdout: "SSH_AGENT_PID=7;"}}}
	agent, err := sshagent.Start(context.Background(), fake, "/run/acme/a.sock")
	if err != nil {
		t.Fatal(err)
	}
	h := agent.Host(ssh.Host{Addr: "127.0.0.1", User: "deploy", Extra: []string{"-o", "UserKnownHostsFile=/run/acme/known_hosts"}})
	want := []string{"-F", "none", "-o", "IdentityAgent=/run/acme/a.sock", "-o", "IdentityFile=none",
		"-o", "UserKnownHostsFile=/run/acme/known_hosts"}
	if !slices.Equal(h.Extra, want) {
		t.Fatalf("Extra = %v, want %v", h.Extra, want)
	}
	if h.Addr != "127.0.0.1" || h.User != "deploy" {
		t.Fatalf("the host itself must be kept: %+v", h)
	}
}
