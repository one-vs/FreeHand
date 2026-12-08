// Package sandbox runs bash tool commands inside a WSL2 distribution, each
// command in its own bubblewrap (bwrap) sandbox that sees only the agent's
// worktree, mounted at /work, and the distribution's system directories.
package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/tool"
)

// Network modes.
const (
	// NetworkHost shares the distribution's network.
	NetworkHost = "host"
	// NetworkNone gives the sandbox its own network namespace with only lo.
	NetworkNone = "none"
)

// WorkDir is where the worktree is mounted inside the sandbox.
const WorkDir = "/work"

// RunEnv is the environment variable that carries a command's run label.
const RunEnv = "FREEHAND_RUN"

// WSL is an Executor that runs commands in a WSL2 distribution.
type WSL struct {
	// Distro is the distribution name; empty means the default one.
	Distro string
	// Network is NetworkHost (the default when empty) or NetworkNone.
	Network string
	// NoSandbox runs commands with plain bash in the worktree, without
	// bwrap; the whole distribution and /mnt are then visible. For
	// debugging only.
	NoSandbox bool
	// WSLPath is the wsl.exe to run; empty means "wsl.exe" from PATH.
	WSLPath string

	exe      string
	worktree string // worktree path inside the distribution
	started  bool

	mu  sync.Mutex
	ctl *control
}

var _ tool.Executor = (*WSL)(nil)

// ErrNoWSL is returned by Start when wsl.exe is not available.
var ErrNoWSL = errors.New("wsl.exe not found: install WSL2 (wsl --install) or set executor to local")

// wrapScript runs bwrap with its info fd (3) redirected to the file named by
// $1 and removes the file afterwards. The remaining arguments are the bwrap
// command line.
const wrapScript = `info=$1; shift; "$@" 3>"$info"; rc=$?; rm -f -- "$info"; exit $rc`

// plainScript runs $3 with bash -lc in directory $1 with the run label $2.
const plainScript = `cd -- "$1" || exit 1; export ` + RunEnv + `=$2; exec bash -lc "$3"`

// killFunc defines fh_kill INFO RUN, which kills the run labelled RUN: the
// sandbox's PID 1 read from the bwrap info file INFO (its death ends the
// whole PID namespace), the bwrap process found by its command line, and
// every process whose environment carries the label. It repeats the
// environment scan until nothing is found.
const killFunc = `fh_kill() {
  info=$1; run=$2
  if [ -r "$info" ]; then
    pid=$(sed -n 's/.*"child-pid": *\([0-9][0-9]*\).*/\1/p' "$info")
    [ -n "$pid" ] && kill -KILL "$pid" 2>/dev/null
  fi
  pkill -KILL -f -- "[-]-setenv ` + RunEnv + ` $run" 2>/dev/null
  i=0
  while [ $i -lt 20 ]; do
    found=
    for f in $(grep -lsxzF -- "` + RunEnv + `=$run" /proc/[0-9]*/environ); do
      p=${f#/proc/}; kill -KILL "${p%/environ}" 2>/dev/null; found=1
    done
    [ -z "$found" ] && break
    i=$((i+1)); sleep 0.05
  done
  rm -f -- "$info"
}
`

// killScript kills the run labelled $2 whose bwrap info file is $1.
const killScript = killFunc + `fh_kill "$1" "$2"; exit 0`

// controlScript reads "INFO RUN" lines and answers each with "done RUN"
// after killing that run. It keeps one session open in the distribution so
// that a cancel does not have to start wsl.exe.
const controlScript = killFunc + `while read -r info run; do fh_kill "$info" "$run"; echo "done $run"; done`

// probeScript checks the sandbox prerequisites for worktree $1 and exits
// with 101 (no bwrap), 102 (no worktree) or 103 (bwrap cannot create
// namespaces; its message is on stderr).
const probeScript = `command -v bwrap >/dev/null 2>&1 || exit 101
[ -d "$1" ] || exit 102
[ "$2" = plain ] && exit 0
bwrap --unshare-user --unshare-pid --ro-bind / / true || exit 103`

// Start resolves the distribution, warms it up, maps the worktree into it
// and checks that bwrap can create user and PID namespaces there.
func (w *WSL) Start(ctx context.Context, s tool.SessionEnv) error {
	switch w.Network {
	case "", NetworkHost, NetworkNone:
	default:
		return fmt.Errorf("wsl: unknown network %q: use host or none", w.Network)
	}
	w.exe = w.WSLPath
	if w.exe == "" {
		p, err := exec.LookPath("wsl.exe")
		if err != nil {
			return ErrNoWSL
		}
		w.exe = p
	}
	wt, distro, err := DistroPath(s.Workdir)
	if err != nil {
		return err
	}
	if distro != "" {
		if w.Distro != "" && !strings.EqualFold(w.Distro, distro) {
			return fmt.Errorf("wsl: worktree %s is in distribution %s, not %s", s.Workdir, distro, w.Distro)
		}
		w.Distro = distro
	}
	w.worktree = wt
	// The first call boots the VM when it is stopped; it also names the
	// default distribution.
	out, err := w.output(ctx, "sh", "-c", `printf %s "$WSL_DISTRO_NAME"`)
	if err != nil {
		return fmt.Errorf("wsl: cannot start distribution %s: %v: %s", w.distroName(), err, strings.TrimSpace(out))
	}
	if w.Distro == "" {
		w.Distro = strings.TrimSpace(out)
	}
	mode := "sandbox"
	if w.NoSandbox {
		mode = "plain"
	}
	out, err = w.output(ctx, "sh", "-c", probeScript, "sh", wt, mode)
	if err != nil {
		var ee *exec.ExitError
		code := -1
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		switch code {
		case 101:
			return fmt.Errorf("wsl: bwrap not found in distribution %s; install it there: sudo apt install bubblewrap", w.Distro)
		case 102:
			return fmt.Errorf("wsl: worktree %s (%s in distribution %s) does not exist", s.Workdir, wt, w.Distro)
		case 103:
			return fmt.Errorf("wsl: bwrap cannot create user namespaces in distribution %s: %s; "+
				"enable unprivileged user namespaces (on Ubuntu 24.04+ add an AppArmor profile for bwrap or set "+
				"kernel.apparmor_restrict_unprivileged_userns=0) or set wsl.sandbox to false",
				w.Distro, strings.TrimSpace(out))
		}
		return fmt.Errorf("wsl: probe failed in distribution %s: %v: %s", w.Distro, err, strings.TrimSpace(out))
	}
	if c, err := startControl(w.exe, append(w.prefix(), "sh", "-c", controlScript)); err == nil {
		w.mu.Lock()
		w.ctl = c
		w.mu.Unlock()
	}
	w.started = true
	return nil
}

// Worktree returns the worktree path inside the distribution after Start.
func (w *WSL) Worktree() string { return w.worktree }

// Exec runs req.Command with bash -lc in a fresh sandbox whose working
// directory is /work. req.Env and req.Dir are ignored: the sandbox gets a
// fixed minimal environment and the worktree given to Start. On cancel or
// timeout the sandbox's PID namespace, every process carrying the run label
// and the local wsl.exe are killed.
func (w *WSL) Exec(ctx context.Context, req tool.ExecRequest) (int, bool, error) {
	if !w.started {
		return -1, false, errors.New("wsl: executor not started")
	}
	run, err := newRunID()
	if err != nil {
		return -1, false, err
	}
	info := "/tmp/freehand-" + run + ".json"
	cmd := exec.Command(w.exe, w.ExecArgs(run, info, req.Command)...)
	cmd.Env = wslEnv()
	// wsl.exe writes each stream at its own offset when handed a file, so
	// the output always goes through pipes.
	out := struct{ io.Writer }{req.Out}
	cmd.Stdout = out
	cmd.Stderr = out
	p, err := proc.Start(cmd)
	if err != nil {
		return -1, false, err
	}
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, _, err := p.Wait(context.Background())
		done <- result{code, err}
	}()
	var timer <-chan time.Time
	if req.Timeout > 0 {
		t := time.NewTimer(req.Timeout)
		defer t.Stop()
		timer = t.C
	}
	select {
	case r := <-done:
		return r.code, false, r.err
	case <-ctx.Done():
	case <-timer:
	}
	w.kill(run, info)
	// wsl.exe normally exits once the Linux side is dead; it is killed only
	// when it does not.
	var r result
	select {
	case r = <-done:
	case <-time.After(2 * time.Second):
		_ = p.KillTree()
		r = <-done
	}
	if r.err != nil {
		return -1, true, r.err
	}
	return r.code, true, nil
}

// ExecArgs returns the wsl.exe arguments that run command with run label
// run, bwrap writing its info JSON to the distribution file info.
func (w *WSL) ExecArgs(run, info, command string) []string {
	args := w.prefix()
	if w.NoSandbox {
		return append(args, "bash", "-c", plainScript, "bash", w.worktree, run, command)
	}
	args = append(args, "sh", "-c", wrapScript, "sh", info, "bwrap",
		"--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup-try")
	if w.Network == NetworkNone {
		args = append(args, "--unshare-net")
	}
	args = append(args,
		"--ro-bind", "/usr", "/usr",
		"--ro-bind", "/etc", "/etc",
		"--ro-bind-try", "/opt", "/opt",
		"--symlink", "usr/bin", "/bin",
		"--symlink", "usr/sbin", "/sbin",
		"--symlink", "usr/lib", "/lib",
		"--symlink", "usr/lib64", "/lib64",
		"--proc", "/proc", "--dev", "/dev",
		"--tmpfs", "/tmp", "--tmpfs", "/home", "--dir", "/home/sandbox",
	)
	if w.Network != NetworkNone {
		// In WSL /etc/resolv.conf links to /mnt/wsl/resolv.conf; only that
		// file is made visible.
		args = append(args, "--ro-bind-try", "/mnt/wsl/resolv.conf", "/mnt/wsl/resolv.conf")
	}
	args = append(args,
		"--bind", w.worktree, WorkDir, "--chdir", WorkDir,
		"--clearenv",
		"--setenv", "PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"--setenv", "HOME", "/home/sandbox",
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "TERM", "dumb",
		"--setenv", RunEnv, run,
		"--info-fd", "3",
		"bash", "-lc", command,
	)
	return args
}

// Describe names the shell and the sandbox for the tool description.
func (w *WSL) Describe() tool.ShellInfo {
	d := w.distroName()
	if w.NoSandbox {
		return tool.ShellInfo{Name: "bash", Note: "Commands run with bash in WSL (" + d + "), starting in the project directory " + w.worktree + "."}
	}
	net := "the network is available"
	if w.Network == NetworkNone {
		net = "there is no network"
	}
	return tool.ShellInfo{Name: "bash", Note: "Commands run with bash in an isolated Linux sandbox (WSL " + d +
		"): only the project is visible, at /work (the working directory); each command starts with empty /tmp and $HOME, " +
		"so only files under /work persist between commands; " + net + "."}
}

// Close stops the control shell. Every command's sandbox ends with the
// command, so nothing else is left running.
func (w *WSL) Close() error {
	w.mu.Lock()
	c := w.ctl
	w.ctl = nil
	w.mu.Unlock()
	if c != nil {
		c.stop()
	}
	return nil
}

func (w *WSL) prefix() []string {
	var args []string
	if w.Distro != "" {
		args = append(args, "-d", w.Distro)
	}
	return append(args, "--cd", "/", "-e")
}

func (w *WSL) distroName() string {
	if w.Distro == "" {
		return "default distribution"
	}
	return w.Distro
}

// output runs argv in the distribution and returns its combined output.
func (w *WSL) output(ctx context.Context, argv ...string) (string, error) {
	cmd := exec.CommandContext(ctx, w.exe, append(w.prefix(), argv...)...)
	cmd.Env = wslEnv()
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

// wslEnv makes wsl.exe print its own messages in UTF-8.
func wslEnv() []string { return append(os.Environ(), "WSL_UTF8=1") }

func newRunID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// DistroPath maps a host worktree path to its path inside WSL. A drive path
// C:\x\y becomes /mnt/c/x/y; \\wsl$\D\x and \\wsl.localhost\D\x become /x in
// distribution D (returned); a path starting with / is already inside the
// distribution.
func DistroPath(p string) (path, distro string, err error) {
	if p == "" {
		return "", "", errors.New("wsl: empty worktree path")
	}
	if strings.HasPrefix(p, "/") {
		return p, "", nil
	}
	if len(p) >= 2 && p[1] == ':' && isLetter(p[0]) {
		rest := strings.ReplaceAll(p[2:], `\`, "/")
		if rest == "" || rest[0] != '/' {
			rest = "/" + rest
		}
		return strings.TrimSuffix("/mnt/"+strings.ToLower(p[:1])+rest, "/"), "", nil
	}
	s := strings.ReplaceAll(p, `\`, "/")
	for _, pre := range []string{"//wsl$/", "//wsl.localhost/", "//?/UNC/wsl$/", "//?/UNC/wsl.localhost/"} {
		if len(s) > len(pre) && strings.EqualFold(s[:len(pre)], pre) {
			rest := s[len(pre):]
			d, sub, _ := strings.Cut(rest, "/")
			return "/" + sub, d, nil
		}
	}
	return "", "", fmt.Errorf("wsl: cannot map worktree path %s into WSL: use a drive path, a \\\\wsl$ path or a Linux path", p)
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
