package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"path"
	"strings"
)

// DefaultWorktreeRoot is where wsl.worktree_root puts worktrees when it is
// set to true: in the distribution's own file system, under its user's home.
const DefaultWorktreeRoot = "~/.freehand/worktrees"

// WorktreeRoot makes the folder root (a Linux path; "~" is the distribution
// user's home) inside distro ("" for the default one) and returns it as the
// host sees it (\\wsl.localhost\<distro>\...) and as the distribution does.
// Worktrees made there live on the distribution's own file system rather than
// on a Windows drive under /mnt, which file-heavy commands (builds, package
// installs) run much faster on (R22); the harness reaches them through the
// \\wsl.localhost share, which is slower for its own git calls.
func WorktreeRoot(ctx context.Context, distro, root string) (host, linux string, err error) {
	w := &WSL{Distro: distro}
	exe, err := exec.LookPath("wsl.exe")
	if err != nil {
		return "", "", ErrNoWSL
	}
	bin, err := w.hostBinary()
	if err != nil {
		return "", "", err
	}
	h, err := acquireHost(ctx, exe, distro, bin, 0)
	if err != nil {
		return "", "", fmt.Errorf("wsl: cannot start the sandbox host in distribution %s: %v", w.distroName(), err)
	}
	defer releaseHost(h)
	if root == "" {
		root = DefaultWorktreeRoot
	}
	if root == "~" || strings.HasPrefix(root, "~/") {
		root = h.info.Home + root[1:]
	}
	if !strings.HasPrefix(root, "/") {
		return "", "", fmt.Errorf("wsl.worktree_root %q: use a Linux path (/... or ~/...)", root)
	}
	linux = path.Clean(root)
	r, err := h.call(ctx, message{Op: "exec", Run: "worktree-root", Argv: []string{"mkdir", "-p", linux}})
	if err != nil {
		return "", "", err
	}
	if r.Code != 0 {
		return "", "", fmt.Errorf("wsl: cannot make %s in distribution %s (exit %d)", linux, h.info.Distro, r.Code)
	}
	return `\\wsl.localhost\` + h.info.Distro + strings.ReplaceAll(linux, "/", `\`), linux, nil
}
