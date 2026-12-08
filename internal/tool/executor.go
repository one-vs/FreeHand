package tool

import (
	"context"
	"io"
	"os/exec"
	"time"

	"github.com/one-vs/freehand-go/internal/proc"
)

// SessionEnv describes the session an Executor is prepared for.
type SessionEnv struct {
	// Workdir is the agent's working directory (worktree) on the host.
	Workdir string
	// SessionDir is the session directory on the host.
	SessionDir string
}

// ShellInfo names the shell commands run in, for the tool description.
type ShellInfo struct {
	// Name is a short shell name, for example "bash" or "pwsh".
	Name string
	// Note is an optional sentence describing the environment, for example
	// what is visible and what persists between commands.
	Note string
}

// ExecRequest is one command handed to an Executor.
type ExecRequest struct {
	// Command is the shell script.
	Command string
	// Timeout kills the command when it elapses; 0 means no timeout.
	Timeout time.Duration
	// Out receives the combined stdout and stderr.
	Out io.Writer
	// Env is the environment prepared for the call from the host
	// environment; executors that isolate the command may ignore it.
	Env []string
	// Dir is the working directory on the host; executors bound to a
	// worktree at Start may ignore it.
	Dir string
}

// Executor runs bash tool commands somewhere: on the host or in a sandbox.
type Executor interface {
	// Start prepares the executor for one session: checks, path mapping,
	// warm-up. An error here fails the session before any command runs.
	Start(ctx context.Context, s SessionEnv) error
	// Exec runs one command. When ctx is done or the timeout elapses the
	// command and everything it started are killed and killed is true.
	// err reports only failures to run, not a non-zero exit.
	Exec(ctx context.Context, req ExecRequest) (exitCode int, killed bool, err error)
	// Describe names the shell for the tool description.
	Describe() ShellInfo
	// Close releases what Start acquired.
	Close() error
}

// Local runs commands on the host with a located shell, each in its own
// process group (a Job Object on Windows) so the whole tree can be killed.
type Local struct {
	Shell proc.Shell
}

// Start does nothing; the shell is located when Local is built.
func (l *Local) Start(context.Context, SessionEnv) error { return nil }

// Exec runs req.Command with "<shell> -lc" in req.Dir with req.Env.
func (l *Local) Exec(ctx context.Context, req ExecRequest) (int, bool, error) {
	argv := l.Shell.Argv("-lc", req.Command)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = req.Dir
	cmd.Env = req.Env
	cmd.Stdout = req.Out
	cmd.Stderr = req.Out
	// cmd.Stdin stays nil: the command reads from the null device.
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	return proc.Run(ctx, cmd)
}

// Describe names the located shell.
func (l *Local) Describe() ShellInfo {
	switch l.Shell.Kind {
	case proc.KindPwsh:
		return ShellInfo{Name: "pwsh"}
	case proc.KindWSL:
		return ShellInfo{Name: "bash", Note: "Commands run in WSL bash."}
	case proc.KindGitBash:
		return ShellInfo{Name: "bash", Note: "Commands run in Git Bash."}
	}
	return ShellInfo{Name: "bash"}
}

// Close does nothing.
func (l *Local) Close() error { return nil }
