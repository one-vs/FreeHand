package server

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/sandbox"
)

// worktreeRootIn makes a folder inside a WSL distribution and returns its
// host and Linux paths (sandbox.WorktreeRoot; tests replace it).
var worktreeRootIn = sandbox.WorktreeRoot

// worktreeHome is where the worktree of a new web session (and of the
// workbench's worktree-add) goes, and the settings the session then runs with. With "executor": "wsl" and
// wsl.worktree_root in config.json it is that folder inside the distribution
// (as the host sees it), and the session gets the executor and wsl keys, which
// a new session's config does not take from config.json; otherwise "" (the
// home's worktrees folder) and nil. wsl.worktree_root without the wsl executor
// is refused.
func worktreeHome() (string, *config.Doc, error) {
	settings := config.LoadSettings()
	root, on, err := sandbox.WorktreeRootKey(settings.GetPath(config.Path("wsl", "worktree_root")))
	if err != nil {
		return "", nil, apiErr(http.StatusBadRequest, err.Error())
	}
	if !on {
		return "", nil, nil
	}
	if !strings.EqualFold(strings.TrimSpace(settings.String("executor")), agent.ExecutorWSL) {
		return "", nil, apiErr(http.StatusBadRequest, `wsl.worktree_root puts worktrees in the WSL distribution `+
			`the commands run in: it needs "executor": "wsl"`)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	host, _, err := worktreeRootIn(ctx, settings.GetPath(config.Path("wsl", "distro")).String(), root)
	if err != nil {
		return "", nil, apiErr(http.StatusConflict, err.Error())
	}
	over := config.NewDoc()
	for _, k := range []string{"executor", "wsl"} {
		if r := settings.Get(k); r.Exists() {
			_ = over.SetRaw(k, []byte(r.Raw))
		}
	}
	return host, over, nil
}
