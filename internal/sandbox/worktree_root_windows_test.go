//go:build windows

package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWorktreeRootInDistro (R22, H.8): a worktree under wsl.worktree_root
// lives in the distribution's file system; the sandbox works in it as in one
// on a Windows drive. It notes how long a file-heavy command takes in each
// (inside the sandbox) and how long the harness side takes (Windows writing
// files and running git there).
func TestWorktreeRootInDistro(t *testing.T) {
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		t.Skip("wsl.exe not available")
	}
	ctx := context.Background()
	hostRoot, linuxRoot, err := WorktreeRoot(ctx, "", "~/.freehand/worktrees-test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hostRoot, `\\wsl.localhost\`) || !strings.HasPrefix(linuxRoot, "/") || strings.Contains(linuxRoot, "~") {
		t.Fatalf("root: %s %s", hostRoot, linuxRoot)
	}
	name := fmt.Sprintf("measure-%d", time.Now().UnixNano())
	inDistro := filepath.Join(hostRoot, name)
	if err := os.MkdirAll(inDistro, 0o755); err != nil {
		t.Fatal(err)
	}
	onDrive := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(onDrive, 0o755); err != nil {
		t.Fatal(err)
	}
	const files = 300
	heavy := fmt.Sprintf("git init -q . && for i in $(seq %d); do echo $i > f$i.txt; done && "+
		"git add -A && git -c user.email=t@t -c user.name=t commit -qm x && git status --short | wc -l && "+
		"find . -name '*.txt' | xargs cat | wc -l", files)
	measure := func(dir string) (inside, harness time.Duration) {
		w := started(t, &WSL{Network: NetworkNone}, dir)
		r := run(t, ctx, w, heavy, 5*time.Minute)
		if r.code != 0 || !strings.Contains(r.out, fmt.Sprint(files)) {
			t.Fatalf("%s: code %d: %s", dir, r.code, r.out)
		}
		t0 := time.Now()
		for i := range 200 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("h%d.txt", i)), []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git := exec.Command("git", "-c", "safe.directory=*", "status", "--short")
		git.Dir = dir
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git status on the host in %s: %v %s", dir, err, out)
		}
		return r.dur, time.Since(t0)
	}
	di, dh := measure(onDrive)
	xi, xh := measure(inDistro)
	t.Logf("%d files, git add/commit/status, read back — in the sandbox: drive (/mnt, 9p) %v, distribution file system %v (%.1fx)",
		files, di.Round(time.Millisecond), xi.Round(time.Millisecond), float64(di)/float64(xi))
	t.Logf("harness side (Windows writes 200 files, git status): drive %v, \\wsl.localhost %v (%.1fx)",
		dh.Round(time.Millisecond), xh.Round(time.Millisecond), float64(xh)/float64(dh))
	_ = os.RemoveAll(hostRoot) // the test root only
}
