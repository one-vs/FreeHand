//go:build windows

package proc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// bareMachine clears every place the shell search looks at, so a test can put
// back only what it needs.
func bareMachine(t *testing.T) string {
	t.Helper()
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	for _, k := range []string{"ProgramW6432", "ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA", EnvHideShells} {
		t.Setenv(k, "")
	}
	t.Setenv("SystemRoot", filepath.Join(empty, "Windows"))
	return empty
}

func touch(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNoShellAtAllOnABareMachine(t *testing.T) {
	bareMachine(t)
	if _, err := FindGitBash(); !errors.Is(err, ErrNoGitBash) {
		t.Fatalf("FindGitBash: %v", err)
	}
	if _, err := FindWSL(); !errors.Is(err, ErrNoWSL) {
		t.Fatalf("FindWSL: %v", err)
	}
	if _, err := FindPowerShell(); !errors.Is(err, ErrNoPowerShell) {
		t.Fatalf("FindPowerShell: %v", err)
	}
	if _, err := FindPwsh(); !errors.Is(err, ErrNoPwsh) {
		t.Fatalf("FindPwsh: %v", err)
	}
	if _, err := findShell(); !errors.Is(err, ErrNoBash) {
		t.Fatalf("findShell: %v", err)
	}
}

func TestGitBashIsFoundInTheProgramFolders(t *testing.T) {
	root := bareMachine(t)
	pf := filepath.Join(root, "pf")
	t.Setenv("ProgramFiles", pf)
	want := touch(t, filepath.Join(pf, "Git", "bin", "bash.exe"))
	s, err := FindGitBash()
	if err != nil || s.Kind != KindGitBash || s.Path != want {
		t.Fatalf("FindGitBash = %+v, %v", s, err)
	}
	if s, err := findShell(); err != nil || s.Path != want {
		t.Fatalf("findShell = %+v, %v", s, err)
	}
	t.Setenv(EnvHideShells, "gitbash")
	if _, err := FindGitBash(); !errors.Is(err, ErrNoGitBash) {
		t.Fatalf("a hidden Git Bash is found: %v", err)
	}
}

func TestGitBashIsFoundBesideGitOnPath(t *testing.T) {
	root := bareMachine(t)
	git := filepath.Join(root, "Git")
	touch(t, filepath.Join(git, "cmd", "git.exe"))
	want := touch(t, filepath.Join(git, "bin", "bash.exe"))
	t.Setenv("PATH", filepath.Join(git, "cmd"))
	if got := gitBash(); got != want {
		t.Fatalf("gitBash = %q, want %q", got, want)
	}
}

func TestABashOnPathIsUsedUnlessItIsTheSystemOne(t *testing.T) {
	root := bareMachine(t)
	own := filepath.Join(root, "tools")
	touch(t, filepath.Join(own, "bash.exe"))
	t.Setenv("PATH", own)
	if got := gitBash(); got != filepath.Join(own, "bash.exe") {
		t.Fatalf("gitBash = %q", got)
	}
	apps := filepath.Join(root, "Microsoft", "WindowsApps")
	touch(t, filepath.Join(apps, "bash.exe"))
	t.Setenv("PATH", apps)
	if got := gitBash(); got != "" {
		t.Fatalf("the WindowsApps launcher is taken for Git Bash: %q", got)
	}
}

func TestIsSystemBash(t *testing.T) {
	t.Setenv("SystemRoot", `C:\Windows`)
	for p, want := range map[string]bool{
		`C:\Windows\System32\bash.exe`:                            true,
		`c:\windows\system32\BASH.EXE`:                            true,
		`C:\WindowsOld\bash.exe`:                                  false,
		`C:\Users\a\AppData\Local\Microsoft\WindowsApps\bash.exe`: true,
		`C:\Program Files\Git\bin\bash.exe`:                       false,
	} {
		if got := isSystemBash(p); got != want {
			t.Errorf("isSystemBash(%q) = %v, want %v", p, got, want)
		}
	}
	t.Setenv("SystemRoot", "")
	if isSystemBash(`C:\Windows\System32\bash.exe`) {
		t.Error("without SystemRoot a path is taken as the system's by its folder")
	}
}

func TestPowerShellIsLookedForUnderSystemRoot(t *testing.T) {
	root := bareMachine(t)
	sys := filepath.Join(root, "Win")
	t.Setenv("SystemRoot", sys)
	if got := powershellPath(); got != "" {
		t.Fatalf("powershellPath without the file = %q", got)
	}
	want := touch(t, filepath.Join(sys, "System32", "WindowsPowerShell", "v1.0", "powershell.exe"))
	s, err := FindPowerShell()
	if err != nil || s.Path != want || s.Kind != KindPowerShell {
		t.Fatalf("FindPowerShell = %+v, %v", s, err)
	}
}

func TestWSLAndPwshAreFoundOnPath(t *testing.T) {
	root := bareMachine(t)
	bin := filepath.Join(root, "bin")
	touch(t, filepath.Join(bin, "wsl.exe"))
	touch(t, filepath.Join(bin, "pwsh.exe"))
	t.Setenv("PATH", bin)
	if s, err := FindWSL(); err != nil || s.Kind != KindWSL || filepath.Dir(s.Path) != bin {
		t.Fatalf("FindWSL = %+v, %v", s, err)
	}
	if s, err := findShell(); err != nil || s.Kind != KindWSL {
		t.Fatalf("findShell without Git Bash = %+v, %v", s, err)
	}
	if s, err := FindPwsh(); err != nil || s.Kind != KindPwsh || filepath.Dir(s.Path) != bin {
		t.Fatalf("FindPwsh = %+v, %v", s, err)
	}
	t.Setenv(EnvHideShells, "wsl")
	if _, err := FindWSL(); !errors.Is(err, ErrNoWSL) {
		t.Fatalf("a hidden WSL is found: %v", err)
	}
}

func TestSuperviseIsRefusedOnWindows(t *testing.T) {
	if code := Supervise([]string{"x"}); code != 2 {
		t.Fatalf("Supervise = %d", code)
	}
}
