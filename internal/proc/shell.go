package proc

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

// Kind tells how a Shell is invoked and how host paths look inside it.
type Kind int

const (
	// KindPOSIX is a bash or sh on a POSIX system.
	KindPOSIX Kind = iota
	// KindGitBash is the bash shipped with Git for Windows.
	KindGitBash
	// KindWSL is bash inside the Windows Subsystem for Linux, run via wsl.exe.
	KindWSL
	// KindPwsh is PowerShell 7 (pwsh).
	KindPwsh
)

// ErrNoPwsh is returned when the pwsh shell is requested but not on PATH.
var ErrNoPwsh = errors.New("pwsh not found on PATH: install PowerShell 7 or set shell to bash")

// pwshPreamble switches pwsh's console and pipeline encoding to UTF-8 and
// turns off colored formatting before the script runs.
const pwshPreamble = "[Console]::OutputEncoding=[System.Text.Encoding]::UTF8;" +
	"$OutputEncoding=[System.Text.Encoding]::UTF8;" +
	"if($PSStyle){$PSStyle.OutputRendering='PlainText'};"

// ErrNoBash is returned on Windows when neither Git Bash nor WSL is available.
var ErrNoBash = errors.New("no bash found: install Git for Windows (Git Bash) or WSL; commands need bash to run")

// Shell is a located bash (or sh) executable.
type Shell struct {
	Kind Kind
	Path string
}

// Argv returns the argument vector that runs script with the given shell
// flag, for example "-lc" or "-c".
// For pwsh the flag is ignored and the script runs with
// "-NoProfile -NonInteractive -Command" after a UTF-8 output preamble.
func (s Shell) Argv(flag, script string) []string {
	if s.Kind == KindPwsh {
		return []string{s.Path, "-NoProfile", "-NonInteractive", "-Command", pwshPreamble + "\n" + script}
	}
	if s.Kind == KindWSL {
		return []string{s.Path, "-e", "bash", flag, script}
	}
	return []string{s.Path, flag, script}
}

// HostPath converts a host path to the form the shell understands:
// C:\x\y becomes /c/x/y for Git Bash and /mnt/c/x/y for WSL. Other paths
// are returned unchanged.
func (s Shell) HostPath(p string) string {
	if s.Kind == KindPOSIX || s.Kind == KindPwsh {
		return p
	}
	return windowsToPosix(p, s.Kind == KindWSL)
}

func windowsToPosix(p string, wsl bool) string {
	if len(p) >= 2 && p[1] == ':' && isLetter(p[0]) {
		rest := strings.ReplaceAll(p[2:], `\`, "/")
		if rest != "" && rest[0] != '/' {
			rest = "/" + rest
		}
		prefix := "/"
		if wsl {
			prefix = "/mnt/"
		}
		return prefix + strings.ToLower(p[:1]) + rest
	}
	return p
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

var findOnce = sync.OnceValues(findShell)

// FindShell locates the shell used to run commands. On POSIX systems it is
// bash, else sh. On Windows it is Git Bash, else WSL bash, else ErrNoBash.
// The result is computed once per process.
func FindShell() (Shell, error) { return findOnce() }

// FindPwsh locates pwsh on PATH.
func FindPwsh() (Shell, error) {
	p, err := exec.LookPath("pwsh")
	if err != nil {
		return Shell{}, ErrNoPwsh
	}
	return Shell{Kind: KindPwsh, Path: p}, nil
}

// FindShellNamed locates the shell selected by the configuration key
// "shell": "" or "bash" uses FindShell, "pwsh" uses FindPwsh.
func FindShellNamed(name string) (Shell, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "bash":
		return FindShell()
	case "pwsh":
		return FindPwsh()
	}
	return Shell{}, fmt.Errorf("unknown shell %q: use bash or pwsh", name)
}
