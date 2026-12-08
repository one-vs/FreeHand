//go:build windows

package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/tool"
)

// newWorktrees creates two sibling worktrees under a directory whose name
// has a space and Cyrillic letters.
func newWorktrees(t *testing.T) (wt, sibling string) {
	t.Helper()
	base := filepath.Join(t.TempDir(), "мой проект")
	wt = filepath.Join(base, "wt one")
	sibling = filepath.Join(base, "wt-two")
	for _, d := range []string{wt, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sibling, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	return wt, sibling
}

// started returns a started executor or skips when WSL or bwrap is missing.
func started(t *testing.T, w *WSL, workdir string) *WSL {
	t.Helper()
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		t.Skip("wsl.exe not available")
	}
	t0 := time.Now()
	if err := w.Start(context.Background(), tool.SessionEnv{Workdir: workdir}); err != nil {
		if strings.Contains(err.Error(), "bwrap") || strings.Contains(err.Error(), "cannot start") {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	t.Logf("Start: %v (distro %s, worktree %s)", time.Since(t0), w.Distro, w.Worktree())
	t.Cleanup(func() { _ = w.Close() })
	return w
}

type runResult struct {
	out    string
	code   int
	killed bool
	dur    time.Duration
}

func run(t *testing.T, ctx context.Context, w *WSL, command string, timeout time.Duration) runResult {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	t0 := time.Now()
	code, killed, err := w.Exec(ctx, tool.ExecRequest{Command: command, Timeout: timeout, Out: f})
	dur := time.Since(t0)
	if err != nil {
		t.Fatalf("Exec(%q): %v", command, err)
	}
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return runResult{string(b), code, killed, dur}
}

func TestIsolation(t *testing.T) {
	wt, sibling := newWorktrees(t)
	ctx := context.Background()
	w := started(t, &WSL{Network: NetworkNone}, wt)
	sibWSL, _, _ := DistroPath(sibling)
	hostHome := strings.TrimSpace(mustOutput(t, w, "sh", "-c", `printf %s "$HOME"`))

	r := run(t, ctx, w, "true", 0)
	t.Logf("sandboxed `true`: %v", r.dur)

	checks := []struct {
		name, cmd string
	}{
		{"cwd is /work", `[ "$(pwd)" = /work ]`},
		{"no /mnt/c", `! test -e /mnt/c`},
		{"no /mnt at all", `! test -e /mnt`},
		{"home is private", `[ "$HOME" = /home/sandbox ] && ! test -e "$1"`},
		{"sibling invisible", `! test -e "$2" && ! ls / | grep -q wt-two`},
		{"label set", `[ -n "$FREEHAND_RUN" ]`},
		{"own pid namespace", `[ "$(ps -e --no-headers | wc -l)" -lt 6 ]`},
		{"no dns", `! getent hosts example.com`},
		{"only lo", `[ "$(tail -n +3 /proc/net/dev | grep -vc ' lo:')" = 0 ]`},
		{"curl fails", `! command -v curl >/dev/null || ! curl -sS -m 5 -o /dev/null http://example.com`},
	}
	for _, c := range checks {
		script := fmt.Sprintf("set -- %s %s\n%s", shq(hostHome), shq(sibWSL), c.cmd)
		r := run(t, ctx, w, script, 30*time.Second)
		if r.code != 0 {
			t.Errorf("%s: exit %d, output %q", c.name, r.code, r.out)
		}
	}

	r = run(t, ctx, w, "printf 'привет\\n' > /work/out.txt && echo done", 30*time.Second)
	if r.code != 0 || !strings.Contains(r.out, "done") {
		t.Fatalf("write: %+v", r)
	}
	b, err := os.ReadFile(filepath.Join(wt, "out.txt"))
	if err != nil || string(b) != "привет\n" {
		t.Errorf("host sees %q, %v", b, err)
	}

	h := started(t, &WSL{Network: NetworkHost}, wt)
	r = run(t, ctx, h, "getent hosts example.com", 30*time.Second)
	if r.code != 0 {
		t.Logf("host network: example.com does not resolve (%q); checking interfaces instead", r.out)
		r = run(t, ctx, h, `[ "$(tail -n +3 /proc/net/dev | grep -vc ' lo:')" -gt 0 ]`, 30*time.Second)
		if r.code != 0 {
			t.Errorf("host network: no interface besides lo: %+v", r)
		}
	}
}

func TestExitCodes(t *testing.T) {
	wt, _ := newWorktrees(t)
	w := started(t, &WSL{}, wt)
	for cmd, want := range map[string]int{"true": 0, "exit 7": 7, "false": 1, "kill -KILL $$": 137} {
		r := run(t, context.Background(), w, cmd, 30*time.Second)
		if r.code != want || r.killed {
			t.Errorf("%q: exit %d killed %v, want %d", cmd, r.code, r.killed, want)
		}
	}
	r := run(t, context.Background(), w, "echo out; echo err >&2; echo 'не ascii'", 30*time.Second)
	for _, s := range []string{"out\n", "err\n", "не ascii\n"} {
		if !strings.Contains(r.out, s) {
			t.Errorf("output %q lacks %q", r.out, s)
		}
	}
}

func TestTimeout(t *testing.T) {
	wt, _ := newWorktrees(t)
	w := started(t, &WSL{}, wt)
	r := run(t, context.Background(), w, `echo "$FREEHAND_RUN"; sleep 1000 & sleep 1000; wait`, 2*time.Second)
	if !r.killed {
		t.Fatalf("not killed: %+v", r)
	}
	if r.dur > 6*time.Second {
		t.Errorf("timeout kill took %v", r.dur)
	}
	t.Logf("2s timeout returned after %v", r.dur)
	assertGone(t, w, strings.TrimSpace(r.out))

	// Through the bash tool: the same text and exit code as on the host.
	out := filepath.Join(t.TempDir(), "t.txt")
	res, err := tool.Bash(context.Background(), tool.BashRequest{
		Command: "echo hi; sleep 100", Timeout: 1.0, OutFile: out, Executor: w, Workdir: wt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Killed || res.ExitCode != tool.KilledExitCode || res.Text != "hi\n[killed after 1s timeout]" {
		t.Errorf("bash: %+v", res)
	}
	res, err = tool.Bash(context.Background(), tool.BashRequest{Command: "exit 3", OutFile: out, Executor: w})
	if err != nil || res.ExitCode != 3 || !strings.HasPrefix(res.Text, "[exit 3, ") {
		t.Errorf("bash exit 3: %+v %v", res, err)
	}
}

func TestNoSandbox(t *testing.T) {
	wt, _ := newWorktrees(t)
	w := started(t, &WSL{NoSandbox: true}, wt)
	r := run(t, context.Background(), w, `pwd; [ -n "$FREEHAND_RUN" ] && echo labelled`, 30*time.Second)
	want, _, _ := DistroPath(wt)
	if r.code != 0 || !strings.Contains(r.out, want+"\n") || !strings.Contains(r.out, "labelled") {
		t.Errorf("plain: %+v, want cwd %s", r, want)
	}
	r = run(t, context.Background(), w, `echo "$FREEHAND_RUN"; sleep 1000 & sleep 1000; wait`, time.Second)
	if !r.killed {
		t.Fatalf("not killed: %+v", r)
	}
	assertGone(t, w, strings.TrimSpace(r.out))
}

func TestParallel(t *testing.T) {
	wt, _ := newWorktrees(t)
	w := started(t, &WSL{}, wt)
	const n = 16
	var wg sync.WaitGroup
	type res struct {
		run      string
		killed   bool
		killTook time.Duration
	}
	results := make([]res, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f, err := os.Create(filepath.Join(t.TempDir(), fmt.Sprintf("p%d", i)))
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			ctx, cancel := context.WithCancel(context.Background())
			var cancelled time.Time
			go func() {
				// Cancel once the command has printed its label.
				for {
					time.Sleep(100 * time.Millisecond)
					if b, _ := os.ReadFile(f.Name()); len(strings.TrimSpace(string(b))) > 0 {
						break
					}
				}
				time.Sleep(300 * time.Millisecond)
				cancelled = time.Now()
				cancel()
			}()
			_, killed, err := w.Exec(ctx, tool.ExecRequest{Command: `echo "$FREEHAND_RUN"; sleep 1000 & sleep 1000; wait`, Out: f})
			took := time.Since(cancelled)
			if err != nil {
				t.Error(err)
			}
			b, _ := os.ReadFile(f.Name())
			results[i] = res{strings.TrimSpace(string(b)), killed, took}
		}(i)
	}
	wg.Wait()
	var maxKill time.Duration
	for i, r := range results {
		if !r.killed || len(r.run) != 16 {
			t.Errorf("sandbox %d: %+v", i, r)
		}
		if r.killTook > maxKill {
			maxKill = r.killTook
		}
	}
	t.Logf("max cancel→return: %v", maxKill)
	if maxKill > 2*time.Second {
		t.Errorf("cancel took %v, want ≤ 2s", maxKill)
	}
	for _, r := range results {
		if len(r.run) == 16 {
			assertGone(t, w, r.run)
		}
	}
}

// assertGone checks that no process in the distribution carries the run
// label, neither on its command line (pgrep -f) nor in its environment.
func assertGone(t *testing.T, w *WSL, run string) {
	t.Helper()
	if len(run) != 16 {
		t.Fatalf("bad run label %q", run)
	}
	// The bracket keeps the pattern from matching this checking shell.
	pat := "[" + run[:1] + "]" + run[1:]
	out, err := w.output(context.Background(), "sh", "-c",
		`pgrep -af -- "$1"; run=$(printf %s "$1" | tr -d '[]'); grep -lsxzF -- "FREEHAND_RUN=$run" /proc/[0-9]*/environ; true`,
		"sh", pat)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("run %s left processes:\n%s", run, out)
	}
}

func mustOutput(t *testing.T, w *WSL, argv ...string) string {
	t.Helper()
	out, err := w.output(context.Background(), argv...)
	if err != nil {
		t.Fatalf("%v: %v: %s", argv, err, out)
	}
	return out
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
