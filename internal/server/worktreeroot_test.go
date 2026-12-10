package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

// worktreeRootFake stands for the WSL distribution: the folders it makes are
// under a temporary folder, and it records what it was asked for.
type worktreeRootFake struct {
	host  string
	calls []string
}

func fakeWorktreeRoot(t *testing.T) *worktreeRootFake {
	t.Helper()
	f := &worktreeRootFake{host: filepath.Join(t.TempDir(), "distro")}
	was := worktreeRootIn
	worktreeRootIn = func(_ context.Context, distro, root string) (string, string, error) {
		f.calls = append(f.calls, distro+" "+root)
		linux := strings.Replace(root, "~", "/home/u", 1)
		host := filepath.Join(f.host, filepath.FromSlash(linux))
		return host, linux, os.MkdirAll(host, 0o755)
	}
	t.Cleanup(func() { worktreeRootIn = was })
	return f
}

// repoClient is a server in a trusted Git repository with one commit.
func repoClient(t *testing.T) *client {
	t.Helper()
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	if _, err := runGit(c.cwd, 20*time.Second, "init", "-q", "-b", "main"); err != nil {
		t.Skip("git: ", err)
	}
	if _, err := runGit(c.cwd, 20*time.Second, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q",
		"--allow-empty", "-m", "x"); err != nil {
		t.Fatal(err)
	}
	trust(t, c.cwd)
	return c
}

// sessionAt is the folder session sid works in and its config.json.
func (c *client) sessionAt(sid string) (string, gjson.Result) {
	c.t.Helper()
	_, opened := c.request("/api/sessions/"+sid, nil)
	state, _ := opened["state"].(map[string]any)
	cwd, _ := state["cwd"].(string)
	raw, _ := os.ReadFile(filepath.Join(home.SessionsPath(), sid, "config.json"))
	return cwd, gjson.ParseBytes(raw)
}

// In executor wsl mode a web session's worktree is made under
// wsl.worktree_root, and the session gets the executor to run its commands
// there. (Opening such a session starts the sandbox host in WSL, which tests
// do not run: the parts create puts together are checked here.)
func TestAWebSessionWorktreeGoesUnderTheWorktreeRootInWSLMode(t *testing.T) {
	c := repoClient(t)
	f := fakeWorktreeRoot(t)
	_ = config.SaveSetting("executor", "wsl")
	_ = config.SaveSetting("wsl", map[string]any{"distro": "Ubuntu-test", "worktree_root": true, "network": "none"})
	under, over, err := worktreeHome()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0] != "Ubuntu-test ~/.freehand/worktrees" {
		t.Fatalf("asked the distribution for %v", f.calls)
	}
	if want := filepath.Join(f.host, "home", "u", ".freehand", "worktrees"); under != want {
		t.Fatalf("worktree root %s, want %s", under, want)
	}
	cfg := gjson.ParseBytes(over.Bytes())
	if cfg.Get("executor").String() != "wsl" || cfg.Get("wsl.distro").String() != "Ubuntu-test" ||
		cfg.Get("wsl.network").String() != "none" {
		t.Fatalf("session settings: %s", over.Bytes())
	}
	target, err := newWorktree(c.cwd, "feature/x", "", under)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(target, resolveDir(filepath.Join(under, "work"))+string(filepath.Separator)) {
		t.Fatalf("the worktree is at %s, not under %s", target, under)
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); err != nil {
		t.Fatalf("no worktree at %s: %v", target, err)
	}
}

// Without wsl.worktree_root the worktree stays in the home's worktrees folder
// and the distribution is not asked.
func TestAWebSessionWorktreeRootUnsetKeepsTheHomeFolder(t *testing.T) {
	c := repoClient(t)
	f := fakeWorktreeRoot(t)
	_ = config.SaveSetting("executor", "wsl")
	st, made := c.request("/api/sessions", map[string]any{"worktree": map[string]any{"branch": "feature/y"}})
	if st != 200 {
		t.Fatalf("worktree session: %d %v", st, made)
	}
	cwd, _ := c.sessionAt(made["id"].(string))
	if len(f.calls) != 0 || !strings.HasPrefix(cwd, resolveDir(home.WorktreesPath())) {
		t.Fatalf("worktree at %s, distribution asked %v", cwd, f.calls)
	}
}

// wsl.worktree_root without the wsl executor is refused before any branch is
// made, as swarm refuses it.
func TestAWebSessionWorktreeRootNeedsTheWSLExecutor(t *testing.T) {
	c := repoClient(t)
	f := fakeWorktreeRoot(t)
	_ = config.SaveSetting("wsl", map[string]any{"worktree_root": true})
	st, out := c.request("/api/sessions", map[string]any{"worktree": map[string]any{"branch": "feature/z"}})
	if st != 400 || !strings.Contains(out["error"].(string), `"executor": "wsl"`) || len(f.calls) != 0 {
		t.Fatalf("%d %v, distribution asked %v", st, out, f.calls)
	}
	if heads, _ := runGit(c.cwd, 20*time.Second, "branch", "--list", "feature/z"); strings.TrimSpace(heads) != "" {
		t.Fatal("the branch was made")
	}
}
