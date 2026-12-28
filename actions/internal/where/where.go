// Package where turns an action's host, plain data, into the runner kit
// commands execute on.
package where

import (
	"github.com/ubgo/lath/kit/runner"
	"github.com/ubgo/lath/kit/ssh"
)

// On is the runner for a host: this machine for the zero Host, ssh otherwise.
func On(h ssh.Host) runner.Runner {
	if h.Addr == "" {
		return runner.Local{}
	}
	return runner.Remote{Host: h}
}
