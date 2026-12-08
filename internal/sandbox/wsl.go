// Package sandbox runs bash tool commands inside a WSL2 distribution, each
// command in its own bubblewrap (bwrap) sandbox that sees only the agent's
// worktree, mounted at /work, and the distribution's system directories.
//
// Commands go through one sandbox host per distribution: a Linux build of
// freehand (`freehand sandbox-host`) started by a single long-lived wsl.exe
// and shared by every executor of the process. The host starts bwrap and
// kills sandboxes with signals inside Linux, so neither running nor
// cancelling a command starts or kills a wsl.exe.
package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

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

// HostBinaryEnv names the Linux freehand binary used as the sandbox host
// when WSL.HostBinary is empty.
const HostBinaryEnv = "FREEHAND_SANDBOX_HOST"

// HostBinaryName is the Linux binary looked for next to the running
// executable.
const HostBinaryName = "freehand-linux"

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
	// MaxParallel bounds the commands running at once in the distribution;
	// 0 means DefaultMaxParallel. The first executor to start the host
	// sets it.
	MaxParallel int
	// WSLPath is the wsl.exe to run; empty means "wsl.exe" from PATH.
	WSLPath string
	// HostBinary is the Linux freehand binary (a host path or a path in
	// the distribution); empty means $FREEHAND_SANDBOX_HOST or
	// freehand-linux next to the running executable.
	HostBinary string

	exe      string
	binary   string // host binary path inside the distribution
	worktree string // worktree path inside the distribution
	reqDist  string // distribution asked for, "" for the default

	mu   sync.Mutex
	host *hostConn
}

var _ tool.Executor = (*WSL)(nil)

// ErrNoWSL is returned by Start when wsl.exe is not available.
var ErrNoWSL = errors.New("wsl.exe not found: install WSL2 (wsl --install) or set executor to local")

// plainScript runs $3 with bash -lc in directory $1 with the run label $2.
const plainScript = `cd -- "$1" || exit 1; export ` + RunEnv + `=$2; exec bash -lc "$3"`

// Start resolves the distribution, starts or joins its sandbox host, maps
// the worktree into it and checks that bwrap can create user and PID
// namespaces there.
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
	bin, err := w.hostBinary()
	if err != nil {
		return err
	}
	w.binary = bin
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
	w.reqDist = w.Distro
	h, err := acquireHost(ctx, w.exe, w.reqDist, w.binary, w.MaxParallel)
	if err != nil {
		return fmt.Errorf("wsl: cannot start the sandbox host in distribution %s: %v", w.distroName(), err)
	}
	if w.Distro == "" {
		w.Distro = h.info.Distro
	}
	mode := "sandbox"
	if w.NoSandbox {
		mode = "plain"
	}
	r, err := h.call(ctx, message{Op: "probe", Worktree: wt, Mode: mode})
	if err != nil {
		releaseHost(h)
		return fmt.Errorf("wsl: probe failed in distribution %s: %v", w.Distro, err)
	}
	switch r.Code {
	case 0:
	case probeNoBwrap:
		releaseHost(h)
		return fmt.Errorf("wsl: bwrap not found in distribution %s; install it there: sudo apt install bubblewrap", w.Distro)
	case probeNoWorktree:
		releaseHost(h)
		return fmt.Errorf("wsl: worktree %s (%s in distribution %s) does not exist", s.Workdir, wt, w.Distro)
	case probeNoUserns:
		releaseHost(h)
		return fmt.Errorf("wsl: bwrap cannot create user namespaces in distribution %s: %s; "+
			"enable unprivileged user namespaces (on Ubuntu 24.04+ add an AppArmor profile for bwrap or set "+
			"kernel.apparmor_restrict_unprivileged_userns=0) or set wsl.sandbox to false", w.Distro, r.Error)
	default:
		releaseHost(h)
		return fmt.Errorf("wsl: probe failed in distribution %s: code %d: %s", w.Distro, r.Code, r.Error)
	}
	w.mu.Lock()
	old := w.host
	w.host = h
	w.mu.Unlock()
	if old != nil {
		releaseHost(old)
	}
	return nil
}

// hostBinary finds the Linux freehand binary and returns its path inside
// the distribution.
func (w *WSL) hostBinary() (string, error) {
	p := w.HostBinary
	if p == "" {
		p = os.Getenv(HostBinaryEnv)
	}
	if p == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		p = filepath.Join(filepath.Dir(exe), HostBinaryName)
	}
	if strings.HasPrefix(p, "/") {
		return p, nil
	}
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("wsl: sandbox host binary %s not found; build it next to freehand: "+
			"GOOS=linux GOARCH=amd64 go build -o %s ./cmd/freehand (or set %s)", p, HostBinaryName, HostBinaryEnv)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	lp, _, err := DistroPath(abs)
	return lp, err
}

// Worktree returns the worktree path inside the distribution after Start.
func (w *WSL) Worktree() string { return w.worktree }

// conn returns the running host, starting a new one when the previous
// host has exited.
func (w *WSL) conn(ctx context.Context) (*hostConn, error) {
	w.mu.Lock()
	h := w.host
	w.mu.Unlock()
	if h == nil {
		return nil, errors.New("wsl: executor not started")
	}
	if h.err() == nil {
		return h, nil
	}
	nh, err := acquireHost(ctx, w.exe, w.reqDist, w.binary, w.MaxParallel)
	if err != nil {
		return nil, fmt.Errorf("wsl: cannot restart the sandbox host: %v", err)
	}
	w.mu.Lock()
	if w.host == h {
		w.host = nh
		w.mu.Unlock()
		releaseHost(h)
		return nh, nil
	}
	cur := w.host
	w.mu.Unlock()
	releaseHost(nh)
	return cur, nil
}

// Exec runs req.Command with bash -lc in a fresh sandbox whose working
// directory is /work. req.Env and req.Dir are ignored: the sandbox gets a
// fixed minimal environment and the worktree given to Start. On cancel or
// timeout the host kills the sandbox and every process carrying the run
// label. When the host dies the command fails with an error and the next
// command starts a new host.
func (w *WSL) Exec(ctx context.Context, req tool.ExecRequest) (int, bool, error) {
	h, err := w.conn(ctx)
	if err != nil {
		return -1, false, err
	}
	select {
	case h.sem <- struct{}{}:
	case <-ctx.Done():
		return -1, true, nil
	}
	defer func() { <-h.sem }()
	run, err := newRunID()
	if err != nil {
		return -1, false, err
	}
	m := message{Op: "exec", Run: run, Argv: w.ExecArgs(run, req.Command)}
	if req.Timeout > 0 {
		m.TimeoutMS = req.Timeout.Milliseconds()
		if m.TimeoutMS == 0 {
			m.TimeoutMS = 1
		}
	}
	id, res, err := h.request(m, req.Out)
	if err != nil {
		return -1, false, err
	}
	var r message
	select {
	case r = <-res:
	case <-ctx.Done():
		_ = h.send(message{Op: "kill", ID: id})
		select {
		case r = <-res:
		case <-time.After(30 * time.Second):
			return -1, true, errors.New("wsl: sandbox host did not confirm the kill")
		}
		r.Killed = true
	}
	if r.Error != "" {
		return -1, r.Killed, errors.New(r.Error)
	}
	return r.Code, r.Killed, nil
}

// scan lists the processes in the distribution that carry run's label.
func (w *WSL) scan(ctx context.Context, run string) ([]int, error) {
	h, err := w.conn(ctx)
	if err != nil {
		return nil, err
	}
	r, err := h.call(ctx, message{Op: "scan", Run: run})
	return r.PIDs, err
}

// ExecArgs returns the command line the host runs for command with run
// label run.
func (w *WSL) ExecArgs(run, command string) []string {
	if w.NoSandbox {
		return []string{"bash", "-c", plainScript, "bash", w.worktree, run, command}
	}
	args := []string{"bwrap",
		"--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup-try"}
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
	return append(args,
		"--bind", w.worktree, WorkDir, "--chdir", WorkDir,
		"--clearenv",
		"--setenv", "PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"--setenv", "HOME", "/home/sandbox",
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "TERM", "dumb",
		"--setenv", RunEnv, run,
		"bash", "-lc", command,
	)
}

// Describe names the shell and the sandbox for the tool description; the note
// follows the bash description, so it says only where commands run.
func (w *WSL) Describe() tool.ShellInfo {
	d := w.distroName()
	if w.NoSandbox {
		return tool.ShellInfo{Name: "bash", Note: "They run in WSL (" + d + "), where the workdir is " + w.worktree + "."}
	}
	net := "the network is available"
	if w.Network == NetworkNone {
		net = "there is no network"
	}
	return tool.ShellInfo{Name: "bash", Note: "They run in an isolated Linux sandbox (WSL " + d + "), where the workdir " +
		"is /work and nothing else of this machine is visible; /tmp and $HOME start empty for each command, so only " +
		"files under /work persist; " + net + "."}
}

// Close releases the sandbox host; the last executor using it stops it.
func (w *WSL) Close() error {
	w.mu.Lock()
	h := w.host
	w.host = nil
	w.mu.Unlock()
	if h != nil {
		releaseHost(h)
	}
	return nil
}

func (w *WSL) distroName() string {
	if w.Distro == "" {
		return "default distribution"
	}
	return w.Distro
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
