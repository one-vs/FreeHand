package workbench

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

// WorktreeParent of the plain fake host names no folder: the home's
// worktrees folder is used.
func (h *fakeHost) WorktreeParent() (string, error) { return "", nil }

// worktreeHost is a fake host that names the folder new worktrees go in, or
// refuses to name one.
type worktreeHost struct {
	*fakeHost
	parent string
	err    error
	asked  int
}

func (h *worktreeHost) WorktreeParent() (string, error) {
	h.asked++
	return h.parent, h.err
}

// worktreeRepo is a workbench served with host over a Git repository with one
// commit, and conversation s1 in it.
func worktreeRepo(t *testing.T, host *worktreeHost) *env {
	t.Helper()
	needGit(t)
	e := setup(t)
	e.create("s1", false)
	gitT(t, e.cwd, "init", "-b", "main")
	must(os.WriteFile(filepath.Join(e.cwd, "a.txt"), []byte("a\n"), 0o644))
	gitT(t, e.cwd, "add", ".")
	gitT(t, e.cwd, "commit", "-m", "initial")
	if host != nil {
		host.fakeHost = e.host
		wb := New(Options{Host: host})
		srv := httptest.NewServer(wb)
		t.Cleanup(func() {
			srv.Close()
			_ = wb.Close()
		})
		e.wb, e.srv = wb, srv
	}
	return e
}

func under(parent, path string) bool {
	return strings.HasPrefix(resolve(path), resolve(parent)+string(filepath.Separator))
}

func TestWorktreeAddGoesUnderTheFolderTheHostNames(t *testing.T) {
	host := &worktreeHost{parent: filepath.Join(t.TempDir(), "distro", "worktrees")}
	e := worktreeRepo(t, host)
	added := e.ok(e.post("git", "s1", map[string]any{"action": "worktree-add", "branch": "task-wsl"}))
	path := added["path"].(string)
	if host.asked != 1 || !under(host.parent, path) {
		t.Fatalf("worktree at %s, host asked %d times, want under %s", path, host.asked, host.parent)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatalf("no worktree at %s: %v", path, err)
	}
	if len(e.host.listed) != 1 || e.host.listed[0] != path {
		t.Fatal(e.host.listed)
	}
}

func TestWorktreeAddRefusedByTheHostMakesNoWorktreeAndNoBranch(t *testing.T) {
	for _, refusal := range []*Error{
		{Msg: `wsl.worktree_root needs "executor": "wsl"`, Status: 400, Code: "error"},
		{Msg: "the WSL distribution is not available", Status: 409, Code: "error"},
	} {
		t.Run(refusal.Msg, func(t *testing.T) {
			host := &worktreeHost{err: refusal}
			e := worktreeRepo(t, host)
			st, out := e.post("git", "s1", map[string]any{"action": "worktree-add", "branch": "task-refused"})
			if st != refusal.Status || out["error"] != refusal.Msg || out["code"] != refusal.Code {
				t.Fatalf("%d %v, want %d %q", st, out, refusal.Status, refusal.Msg)
			}
			if heads := gitT(t, e.cwd, "branch", "--list", "task-refused"); strings.TrimSpace(heads) != "" {
				t.Fatal("the branch was made")
			}
			if list := gitT(t, e.cwd, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
				t.Fatalf("a worktree was made:\n%s", list)
			}
			if entries, _ := os.ReadDir(home.WorktreesPath()); len(entries) != 0 || len(e.host.listed) != 0 {
				t.Fatalf("worktrees folder %v, listed %v", entries, e.host.listed)
			}
		})
	}
}

func TestWorktreeAddWithoutAFolderFromTheHostUsesTheHomeWorktrees(t *testing.T) {
	e := worktreeRepo(t, nil)
	added := e.ok(e.post("git", "s1", map[string]any{"action": "worktree-add", "branch": "task-home"}))
	path := added["path"].(string)
	if !under(home.WorktreesPath(), path) {
		t.Fatalf("worktree at %s, want under %s", path, home.WorktreesPath())
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatalf("no worktree at %s: %v", path, err)
	}
}
