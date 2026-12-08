package swarm

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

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
