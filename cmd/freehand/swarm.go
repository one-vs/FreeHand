package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/sandbox"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/swarm"
	"github.com/one-vs/freehand-go/internal/workspace"
	"github.com/tidwall/gjson"
)

// cmdSwarm runs one agent per task of --tasks, all sharing --plan, at most -j
// at a time (default swarm.max_parallel, at most 16). Each agent works in a
// git worktree of its own, or with --workspace vg in a Virtual Git draft of
// its task (a task whose title is an address project/goal/task leases that
// task; others take vg.addr or any ready task of vg.goal). Every session uses
// the local-engine profile so the shared prefix stays byte-identical. The
// report goes to stdout; nothing is merged.
func (a *app) cmdSwarm(args *args) int {
	if args.str("plan") == "" || args.str("tasks") == "" {
		a.errorf("swarm needs --plan FILE and --tasks FILE.")
		return 2
	}
	plan, err := os.ReadFile(a.abs(args.str("plan")))
	if err != nil {
		a.errorf("%v", err)
		return 2
	}
	text, err := os.ReadFile(a.abs(args.str("tasks")))
	if err != nil {
		a.errorf("%v", err)
		return 2
	}
	tasks := swarm.ParseTasks(string(text))
	if len(tasks) == 0 {
		a.errorf("No tasks in %s: start each with a \"## \" heading or a \"- \" list item.", args.str("tasks"))
		return 2
	}
	jobs := args.int("jobs")
	if !args.has("jobs") {
		jobs = swarmJobs(config.LoadSettings())
	}
	if jobs < 0 || jobs > swarm.MaxParallel {
		a.errorf("-j takes 1 to %d.", swarm.MaxParallel)
		return 2
	}
	overrides := overridesOf(args)
	probe, err := session.NewConfig(a.cwd, false, overrides)
	if err != nil {
		a.errorf("%v", err)
		return 1
	}
	wcfg := workspaceConfig(probe)
	kind, err := workspaceKind(args.str("workspace"), wcfg)
	if err != nil {
		a.errorf("%v", err)
		return 2
	}
	ctx, stop := a.interruptContext()
	defer stop()
	runID := time.Now().Format("20060102-150405")
	cfg := swarm.Config{
		Repo:   a.cwd,
		RunID:  runID,
		Prefix: swarm.BuildPrefix(probe.String("provider"), string(plan)),
		Tasks:  tasks,
		Max:    jobs,
		NewSession: func(_ int, _ swarm.Task, dir string) (string, error) {
			d, err := session.Create(dir, session.CreateOptions{Overrides: overrides})
			if err != nil {
				return "", err
			}
			path := filepath.Join(d, "config.json")
			_, raw, err := config.LoadSessionConfig(path)
			if err != nil {
				return "", err
			}
			doc, err := config.ParseDoc(raw)
			if err != nil {
				return "", err
			}
			_ = doc.Set("profile", "local-engine")
			if kind == workspace.KindVG {
				setVGSession(doc, wcfg)
			} else {
				_ = doc.Set("workspace", kind)
				setExecutor(doc, wcfg)
			}
			return d, config.WriteSessionConfig(path, doc)
		},
		Started: func(i int, r swarm.Result) {
			a.errorf("swarm: agent %d started: %s (%s)", i+1, r.Task, r.Branch)
		},
	}
	if kind == workspace.KindWorktree {
		if cfg.Root, err = swarmWorktreeRoot(ctx, wcfg, a.cwd, runID); err != nil {
			a.errorf("%v", err)
			return 2
		}
	}
	if kind == workspace.KindVG {
		v, closeVG, err := newVG(ctx, wcfg, runID)
		if err != nil {
			a.errorf("%v", err)
			return 2
		}
		defer closeVG()
		for i := range cfg.Tasks {
			if workspace.IsAddr(cfg.Tasks[i].Title) {
				cfg.Tasks[i].Addr = strings.TrimSpace(cfg.Tasks[i].Title)
			}
		}
		cfg.Workspace, cfg.MaxResubmits = v, maxResubmits(wcfg)
	}
	s, err := swarm.New(cfg)
	if err != nil {
		a.errorf("%v", err)
		return 2
	}
	rep, err := s.Run(ctx)
	if rep == nil {
		a.errorf("%v", err)
		return 1
	}
	_, _ = a.stdout.Write([]byte(rep.Format()))
	if err != nil {
		return 130
	}
	for _, r := range rep.Results {
		if r.Status != "done" {
			return 1
		}
	}
	return 0
}

func (a *app) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(a.cwd, strings.TrimSpace(p))
}

// worktreeRootIn makes a folder inside a WSL distribution and returns its
// host and Linux paths (sandbox.WorktreeRoot; tests replace it).
var worktreeRootIn = sandbox.WorktreeRoot

// worktreeRootKey is wsl.worktree_root: on is false when it is unset, null or
// false; true takes sandbox.DefaultWorktreeRoot, a string is the Linux path.
func worktreeRootKey(cfg *config.Doc) (root string, on bool, err error) {
	r := cfg.GetPath(config.Path("wsl", "worktree_root"))
	switch {
	case !r.Exists() || r.Type == gjson.Null || r.Type == gjson.False:
		return "", false, nil
	case r.Type == gjson.True:
		return sandbox.DefaultWorktreeRoot, true, nil
	case r.Type == gjson.String && strings.TrimSpace(r.String()) != "":
		return strings.TrimSpace(r.String()), true, nil
	}
	return "", false, fmt.Errorf("wsl.worktree_root: use true or a Linux path (/... or ~/...), not %s", r.Raw)
}

// swarmWorktreeRoot is the folder the worktrees of run runID go to: "" (next
// to the repository, the workspace's default) unless wsl.worktree_root is
// set, which with "executor": "wsl" puts them in the distribution's own file
// system as <root>/<repo>-swarm/<run> (R22).
func swarmWorktreeRoot(ctx context.Context, cfg *config.Doc, dir, runID string) (string, error) {
	root, on, err := worktreeRootKey(cfg)
	if err != nil || !on {
		return "", err
	}
	if !strings.EqualFold(strings.TrimSpace(cfg.String("executor")), agent.ExecutorWSL) {
		return "", errors.New(`wsl.worktree_root puts worktrees in the WSL distribution the commands run in: ` +
			`it needs "executor": "wsl"`)
	}
	repo, err := workspace.RepoRoot(ctx, dir)
	if err != nil {
		return "", err
	}
	host, _, err := worktreeRootIn(ctx, cfg.GetPath(config.Path("wsl", "distro")).String(), root)
	if err != nil {
		return "", err
	}
	return filepath.Join(host, filepath.Base(repo)+"-swarm", runID), nil
}

// swarmJobs is the setting swarm.max_parallel (the field max_parallel of the
// object swarm); 0 when unset.
func swarmJobs(settings *config.Doc) int {
	return int(settings.GetPath(config.Path("swarm", "max_parallel")).Int())
}
