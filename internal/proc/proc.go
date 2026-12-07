// Package proc starts commands in their own process group so that the whole
// tree they spawn can be killed at once, and locates a bash to run them with.
package proc

import (
	"context"
	"errors"
	"os/exec"
	"sync"
)

// Process is a started command together with the group that contains it and
// every process it spawns.
type Process struct {
	cmd   *exec.Cmd
	group group

	mu   sync.Mutex
	done bool
}

// Start starts cmd in a new process group. The caller must call Wait.
// cmd.SysProcAttr is overwritten.
func Start(cmd *exec.Cmd) (*Process, error) {
	p := &Process{cmd: cmd}
	if err := p.group.start(cmd); err != nil {
		return nil, err
	}
	return p, nil
}

// Pid returns the process id of the started command.
func (p *Process) Pid() int { return p.cmd.Process.Pid }

// KillTree kills the command and every process in its group. It is a no-op
// once Wait has returned.
func (p *Process) KillTree() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return nil
	}
	return p.group.kill(p.cmd)
}

// Wait waits for the command to exit. If ctx is done first, the whole tree is
// killed and killed is true. exitCode is the command's exit status; a command
// ended by a signal reports the negated signal number. err reports only
// failures to wait, not a non-zero exit.
//
// When the command exits on its own, processes it left running in the
// background are not killed.
func (p *Process) Wait(ctx context.Context) (exitCode int, killed bool, err error) {
	waited := make(chan error, 1)
	go func() { waited <- p.cmd.Wait() }()
	var werr error
	select {
	case werr = <-waited:
	case <-ctx.Done():
		killed = true
		_ = p.KillTree()
		werr = <-waited
	}
	p.mu.Lock()
	p.done = true
	p.group.release(killed)
	p.mu.Unlock()
	if werr != nil {
		var ee *exec.ExitError
		if !errors.As(werr, &ee) {
			return -1, killed, werr
		}
	}
	return exitStatus(p.cmd.ProcessState), killed, nil
}

// Run starts cmd in its own group and waits for it, killing the whole tree if
// ctx is done first.
func Run(ctx context.Context, cmd *exec.Cmd) (exitCode int, killed bool, err error) {
	p, err := Start(cmd)
	if err != nil {
		return -1, false, err
	}
	return p.Wait(ctx)
}
