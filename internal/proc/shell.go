package proc

import (
	"errors"
	"fmt"
	"os"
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
	// KindPowerShell is Windows PowerShell 5.1 (powershell.exe), built into Windows.
	KindPowerShell
)

// Name is the value of the configuration key "shell" that selects this kind:
// "bash", "pwsh" or "powershell".
func (k Kind) Name() string {
	switch k {
	case KindPwsh:
		return "pwsh"
	case KindPowerShell:
		return "powershell"
	}
	return "bash"
}

// Label is a human name of the kind, for diagnostics.
func (k Kind) Label() string {
	switch k {
	case KindGitBash:
		return "Git Bash"
	case KindWSL:
		return "WSL bash"
	case KindPwsh:
		return "PowerShell 7"
	case KindPowerShell:
		return "Windows PowerShell 5.1"
	}
	return "bash"
}

// IsPowerShell reports whether the kind runs PowerShell rather than bash.
func (k Kind) IsPowerShell() bool { return k == KindPwsh || k == KindPowerShell }

// ErrNoPwsh is returned when the pwsh shell is requested but not on PATH.
var ErrNoPwsh = errors.New("pwsh not found on PATH: install PowerShell 7 or set shell to bash")

// ErrNoPowerShell is returned when Windows PowerShell 5.1 is requested but
// powershell.exe is missing (or the system is not Windows).
var ErrNoPowerShell = errors.New(`no Windows PowerShell found (%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe)`)

// ErrNoGitBash is returned when Git for Windows (Git Bash) is not installed.
var ErrNoGitBash = errors.New("no Git Bash (Git for Windows) found")

// ErrNoWSL is returned when wsl.exe is not available.
var ErrNoWSL = errors.New("wsl.exe not found")

// ErrNoShell is returned by FindAuto when no usable shell exists.
var ErrNoShell = errors.New("no shell found: install Git for Windows (Git Bash), WSL or PowerShell 7")

// pwshPreamble switches pwsh's console and pipeline encoding to UTF-8 and
// turns off colored formatting before the script runs.
const pwshPreamble = "[Console]::OutputEncoding=[System.Text.Encoding]::UTF8;" +
	"$OutputEncoding=[System.Text.Encoding]::UTF8;" +
	"if($PSStyle){$PSStyle.OutputRendering='PlainText'};"

// powershellPreamble switches Windows PowerShell 5.1's console and pipeline
// encoding to UTF-8 without a byte order mark (5.1 defaults to the OEM code
// page) before the script runs.
const powershellPreamble = "$__u=New-Object System.Text.UTF8Encoding $false;" +
	"[Console]::OutputEncoding=$__u;$OutputEncoding=$__u;Remove-Variable __u;"

// ErrNoBash is returned on Windows when neither Git Bash nor WSL is available.
var ErrNoBash = errors.New("no bash found: install Git for Windows (Git Bash) or WSL; commands need bash to run")

// EnvHideShells lists shells the search treats as missing, comma-separated:
// "gitbash", "wsl", "pwsh", "powershell". It exists for tests that simulate a
// machine without them.
const EnvHideShells = "FREEHAND_HIDE_SHELLS"

func hidden(name string) bool {
	for _, f := range strings.Split(os.Getenv(EnvHideShells), ",") {
		if strings.EqualFold(strings.TrimSpace(f), name) {
			return true
		}
	}
	return false
}

// Shell is a located bash (or sh) executable.
type Shell struct {
	Kind Kind
	Path string
}

// Argv returns the argument vector that runs script with the given shell
// flag, for example "-lc" or "-c".
// For pwsh the flag is ignored and the script runs with
// "-NoProfile -NonInteractive -Command" after a UTF-8 output preamble; for
// Windows PowerShell 5.1 also with "-ExecutionPolicy Bypass".
func (s Shell) Argv(flag, script string) []string {
	switch s.Kind {
	case KindPwsh:
		return []string{s.Path, "-NoProfile", "-NonInteractive", "-Command", pwshPreamble + "\n" + script}
	case KindPowerShell:
		return []string{s.Path, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
			powershellPreamble + "\n" + script}
	case KindWSL:
		return []string{s.Path, "-e", "bash", flag, script}
	}
	return []string{s.Path, flag, script}
}

// HostPath converts a host path to the form the shell understands:
// C:\x\y becomes /c/x/y for Git Bash and /mnt/c/x/y for WSL. Other paths
// are returned unchanged.
func (s Shell) HostPath(p string) string {
	if s.Kind == KindPOSIX || s.Kind.IsPowerShell() {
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

// FindShell locates the bash used to run commands. On POSIX systems it is
// bash, else sh. On Windows it is Git Bash, else WSL bash, else ErrNoBash.
// The result is computed once per process.
func FindShell() (Shell, error) { return findOnce() }

// FindPwsh locates pwsh on PATH.
func FindPwsh() (Shell, error) {
	if hidden("pwsh") {
		return Shell{}, ErrNoPwsh
	}
	p, err := exec.LookPath("pwsh")
	if err != nil {
		return Shell{}, ErrNoPwsh
	}
	return Shell{Kind: KindPwsh, Path: p}, nil
}

// FindPowerShell locates Windows PowerShell 5.1 by its absolute path in the
// Windows system directory (PATH is not consulted).
func FindPowerShell() (Shell, error) {
	if hidden("powershell") {
		return Shell{}, ErrNoPowerShell
	}
	p := powershellPath()
	if p == "" {
		return Shell{}, ErrNoPowerShell
	}
	return Shell{Kind: KindPowerShell, Path: p}, nil
}

// FindAuto locates the first usable shell: on Windows Git Bash, WSL bash,
// PowerShell 7, then Windows PowerShell 5.1; elsewhere bash, then sh.
func FindAuto() (Shell, error) {
	if s, err := FindShell(); err == nil {
		return s, nil
	}
	if s, err := FindPwsh(); err == nil {
		return s, nil
	}
	if s, err := FindPowerShell(); err == nil {
		return s, nil
	}
	return Shell{}, ErrNoShell
}

// FindShellNamed locates the shell selected by the configuration key
// "shell": "" or "auto" uses FindAuto, "bash" FindShell, "pwsh" FindPwsh and
// "powershell" FindPowerShell.
func FindShellNamed(name string) (Shell, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "auto":
		return FindAuto()
	case "bash":
		return FindShell()
	case "pwsh":
		return FindPwsh()
	case "powershell":
		return FindPowerShell()
	}
	return Shell{}, fmt.Errorf("unknown shell %q: use auto, bash, pwsh or powershell", name)
}
