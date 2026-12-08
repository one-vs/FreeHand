package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// Worktree gives each agent a git worktree of the repository on a branch of
// its own, swarm/<run>/<NN-slug>. Nothing is merged: Submit hands nothing
// over and the person reviews and merges each branch.
type Worktree struct {
	// Repo is a directory inside the git repository.
	Repo string
	// Base is the commit the worktrees start from (default HEAD).
	Base string
	// Root holds the worktrees (default <repo>-swarm/<RunID> next to the
	// repository, so its tree stays clean).
	Root string
	// RunID names the run in branch names.
	RunID string

	once    sync.Once
	repo    string
	root    string
	initErr error
	// git takes locks in the shared repository; worktrees are added one at a time.
	gitMu sync.Mutex
}

var _ Workspace = (*Worktree)(nil)

// Kind is KindWorktree.
func (w *Worktree) Kind() string { return KindWorktree }

// Note is empty: a worktree is an ordinary git checkout.
func (w *Worktree) Note() string { return "" }

// Prepare finds the repository and makes the root directory; Open calls it
// once, a caller may call it earlier to fail before any agent starts.
func (w *Worktree) Prepare(ctx context.Context) error {
	w.once.Do(func() {
		w.repo, w.initErr = RepoRoot(ctx, w.Repo)
		if w.initErr != nil {
			return
		}
		w.root = w.Root
		if w.root == "" {
			w.root = filepath.Join(filepath.Dir(w.repo), filepath.Base(w.repo)+"-swarm", w.RunID)
		}
		w.initErr = os.MkdirAll(w.root, 0o755)
	})
	return w.initErr
}

// Open adds the worktree of t on its new branch.
func (w *Worktree) Open(ctx context.Context, t Task) (Handle, error) {
	name := Name(t)
	h := Handle{Label: "swarm/" + w.RunID + "/" + name}
	if err := w.Prepare(ctx); err != nil {
		return h, err
	}
	h.Dir = filepath.Join(w.root, name)
	base := w.Base
	if base == "" {
		base = "HEAD"
	}
	w.gitMu.Lock()
	err := AddWorktree(ctx, w.repo, h.Dir, h.Label, base)
	w.gitMu.Unlock()
	return h, err
}

// Submit hands nothing over: the branch is the result.
func (w *Worktree) Submit(context.Context, Handle, Result) (Outcome, error) {
	return Outcome{Kind: Done}, nil
}

// Close keeps the worktree and its branch for review.
func (w *Worktree) Close(context.Context, Handle) error { return nil }

// gitRun runs git in dir and returns its trimmed output.
func gitRun(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// RepoRoot is the top directory of the git repository holding dir.
func RepoRoot(ctx context.Context, dir string) (string, error) {
	return gitRun(ctx, dir, "rev-parse", "--show-toplevel")
}

// AddWorktree creates dir as a new worktree of repo on a new branch from base.
func AddWorktree(ctx context.Context, repo, dir, branch, base string) error {
	_, err := gitRun(ctx, repo, "worktree", "add", "-b", branch, dir, base)
	return err
}
