package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
)

// benchWorktreeAdd asks the workbench of c for a worktree on branch from
// session sid's folder.
func benchWorktreeAdd(c *client, sid, branch string) (int, map[string]any) {
	c.t.Helper()
	return c.request("/api/workbench/git", map[string]any{"session": sid, "action": "worktree-add", "branch": branch})
}

// In executor wsl mode the workbench's worktree goes under wsl.worktree_root,
// the folder the worktrees of web sessions go in.
func TestWorktreeAddOfTheWorkbenchGoesUnderTheWorktreeRootInWSLMode(t *testing.T) {
	c := repoClient(t)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	f := fakeWorktreeRoot(t)
	_ = config.SaveSetting("executor", "wsl")
	_ = config.SaveSetting("wsl", map[string]any{"distro": "Ubuntu-test", "worktree_root": true})
	st, out := benchWorktreeAdd(c, sid, "feature/w")
	if st != 200 {
		t.Fatalf("worktree-add: %d %v", st, out)
	}
	path, _ := out["path"].(string)
	want := resolveDir(filepath.Join(f.host, "home", "u", ".freehand", "worktrees"))
	if len(f.calls) != 1 || f.calls[0] != "Ubuntu-test ~/.freehand/worktrees" ||
		!strings.HasPrefix(resolveDir(path), want+string(filepath.Separator)) {
		t.Fatalf("worktree at %s, want under %s; distribution asked %v", path, want, f.calls)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatalf("no worktree at %s: %v", path, err)
	}
}

// wsl.worktree_root without the wsl executor is refused as for web sessions:
// no branch and no worktree.
func TestWorktreeAddOfTheWorkbenchRefusesTheWorktreeRootWithoutTheWSLExecutor(t *testing.T) {
	c := repoClient(t)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	f := fakeWorktreeRoot(t)
	_ = config.SaveSetting("wsl", map[string]any{"worktree_root": true})
	st, out := benchWorktreeAdd(c, sid, "feature/v")
	msg, _ := out["error"].(string)
	if st != 400 || !strings.Contains(msg, `"executor": "wsl"`) || len(f.calls) != 0 {
		t.Fatalf("%d %v, distribution asked %v", st, out, f.calls)
	}
	if heads, _ := runGit(c.cwd, 20*time.Second, "branch", "--list", "feature/v"); strings.TrimSpace(heads) != "" {
		t.Fatal("the branch was made")
	}
	if list, _ := runGit(c.cwd, 20*time.Second, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Fatalf("a worktree was made:\n%s", list)
	}
	if entries, _ := os.ReadDir(home.WorktreesPath()); len(entries) != 0 {
		t.Fatalf("worktrees folder: %v", entries)
	}
}
