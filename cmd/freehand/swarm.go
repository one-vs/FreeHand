package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/swarm"
)

// cmdSwarm runs one agent per task of --tasks, all sharing --plan, each in a git
// worktree of its own, at most -j at a time (default swarm.max_parallel, at most
// 16). Every session uses the local-engine profile so the shared prefix stays
// byte-identical. The report goes to stdout; nothing is merged.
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
		jobs = int(config.LoadSettings().Get("swarm.max_parallel").Int())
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
	s, err := swarm.New(swarm.Config{
		Repo:   a.cwd,
		Prefix: swarm.BuildPrefix(probe.String("provider"), string(plan)),
		Tasks:  tasks,
		Max:    jobs,
		NewSession: func(_ int, _ swarm.Task, worktree string) (string, error) {
			d, err := session.Create(worktree, session.CreateOptions{Overrides: overrides})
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
			return d, config.WriteSessionConfig(path, doc)
		},
		Started: func(i int, r swarm.Result) {
			a.errorf("swarm: agent %d started: %s (%s)", i+1, r.Task, r.Branch)
		},
	})
	if err != nil {
		a.errorf("%v", err)
		return 2
	}
	ctx, stop := a.interruptContext()
	defer stop()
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
