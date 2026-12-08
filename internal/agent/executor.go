package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/sandbox"
	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/tidwall/gjson"
)

// Executor kinds, the values of the config key "executor".
const (
	ExecutorLocal = "local"
	ExecutorWSL   = "wsl"
)

// executorStartTimeout bounds starting an executor, a cold WSL boot included.
const executorStartTimeout = 2 * time.Minute

// NewExecutor builds the executor the config selects: nil for "executor"
// "local" (or unset), where bash runs on the host with the configured shell,
// and a sandbox.WSL from the "wsl" object (distro, network, sandbox,
// max_parallel) for "wsl". It does not start it.
func NewExecutor(cfg *config.Doc) (tool.Executor, error) {
	kind := strings.ToLower(strings.TrimSpace(cfg.String("executor")))
	switch kind {
	case "", ExecutorLocal:
		return nil, nil
	case ExecutorWSL:
	default:
		return nil, fmt.Errorf(`config.json: unknown "executor" %q: use "local" or "wsl"`, kind)
	}
	w := &sandbox.WSL{
		Distro:      cfg.GetPath(config.Path("wsl", "distro")).String(),
		Network:     strings.ToLower(cfg.GetPath(config.Path("wsl", "network")).String()),
		MaxParallel: int(cfg.GetPath(config.Path("wsl", "max_parallel")).Int()),
	}
	w.NoSandbox = cfg.GetPath(config.Path("wsl", "sandbox")).Type == gjson.False
	return w, nil
}

// executorWorkdir is the worktree an executor is started for: the config
// key "workdir" (tool.DefaultWorkdir when unset), absolute.
func executorWorkdir(cfg *config.Doc) string {
	wd := cfg.String("workdir")
	if wd == "" {
		wd = tool.DefaultWorkdir
	}
	if strings.HasPrefix(wd, "/") || strings.HasPrefix(wd, `\\`) {
		return wd
	}
	if abs, err := filepath.Abs(wd); err == nil {
		return abs
	}
	return wd
}

// StartExecutor builds and starts the executor the config selects, once per
// agent; it runs before the first model call so the tool description is
// fixed. With "executor" "local" it does nothing.
func (a *Agent) StartExecutor(ctx context.Context) error {
	if a.execStarted {
		return nil
	}
	ex := a.Executor
	if ex == nil {
		var err error
		if ex, err = NewExecutor(a.cfg); err != nil {
			return err
		}
	}
	if ex == nil {
		a.execStarted = true
		a.noteExecutor(nil)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, executorStartTimeout)
	defer cancel()
	if err := ex.Start(ctx, tool.SessionEnv{Workdir: executorWorkdir(a.cfg), SessionDir: a.Dir}); err != nil {
		return err
	}
	a.exec, a.execStarted = ex, true
	a.noteExecutor(ex)
	a.log(fmt.Sprintf("executor: %s", ex.Describe().Note))
	return nil
}

// noteExecutor keeps in meta.json where commands run (only when not on the
// host, so a local session's meta is as before) and, when a resumed session
// runs them elsewhere than it did, tells the model at the next call: paths
// and tools of earlier turns may not apply.
func (a *Agent) noteExecutor(ex tool.Executor) {
	now := ""
	if ex != nil {
		now = ex.Describe().Note
	}
	was, _ := a.meta.vals["executor"].(string)
	if was == now {
		return
	}
	if now == "" {
		a.meta.del("executor")
	} else {
		a.meta.set("executor", now)
	}
	if a.mInt("turn") == 0 {
		return // no turn ran yet (the executor starts with the first one): nothing ran elsewhere before
	}
	before, after := was, now
	if before == "" {
		before = "on this machine"
	}
	if after == "" {
		after = "They now run on this machine, in the workdir from config.json."
	}
	a.notes = append(a.notes, "[harness] commands now run elsewhere than in the earlier turns of this session "+
		"(before: "+before+") "+after+" Paths, files outside the workdir and installed tools from earlier turns may differ.")
}

// Close releases what the agent holds beyond its session files: the started
// executor.
func (a *Agent) Close() error {
	ex := a.exec
	a.exec, a.execStarted = nil, false
	if ex != nil {
		return ex.Close()
	}
	return nil
}
