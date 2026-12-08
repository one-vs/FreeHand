//go:build windows

package proc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func findShell() (Shell, error) {
	if s, err := FindGitBash(); err == nil {
		return s, nil
	}
	if s, err := FindWSL(); err == nil {
		return s, nil
	}
	return Shell{}, ErrNoBash
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// gitBash finds bash.exe from Git for Windows: next to git.exe on PATH, in
// the usual install locations, or a bash.exe on PATH that is not the WSL
// launcher in the Windows system directory.
func gitBash() string {
	var cands []string
	if git, err := exec.LookPath("git.exe"); err == nil {
		d := filepath.Dir(git)
		cands = append(cands,
			cleanJoin(d, "..", "bin", "bash.exe"),       // Git\cmd\git.exe
			cleanJoin(d, "bash.exe"),                    // Git\bin\git.exe
			cleanJoin(d, "..", "..", "bin", "bash.exe"), // Git\mingw64\bin\git.exe
			cleanJoin(d, "..", "..", "usr", "bin", "bash.exe"),
		)
	}
	for _, env := range []string{"ProgramW6432", "ProgramFiles", "ProgramFiles(x86)"} {
		if v := os.Getenv(env); v != "" {
			cands = append(cands, filepath.Join(v, "Git", "bin", "bash.exe"))
		}
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		cands = append(cands, filepath.Join(v, "Programs", "Git", "bin", "bash.exe"))
	}
	for _, c := range cands {
		if isFile(c) {
			return c
		}
	}
	if p, err := exec.LookPath("bash.exe"); err == nil && !isSystemBash(p) {
		return p
	}
	return ""
}

func isSystemBash(p string) bool {
	lp := strings.ToLower(p)
	if sys := os.Getenv("SystemRoot"); sys != "" && strings.HasPrefix(lp, strings.ToLower(sys)+`\`) {
		return true
	}
	return strings.Contains(lp, `\windowsapps\`)
}
func cleanJoin(elem ...string) string { return filepath.Clean(filepath.Join(elem...)) }

func powershellPath() string {
	sys := os.Getenv("SystemRoot")
	if sys == "" {
		sys = `C:\Windows`
	}
	p := filepath.Join(sys, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if isFile(p) {
		return p
	}
	return ""
}

// FindGitBash locates the bash of Git for Windows.
func FindGitBash() (Shell, error) {
	if p := gitBash(); p != "" && !hidden("gitbash") {
		return Shell{Kind: KindGitBash, Path: p}, nil
	}
	return Shell{}, ErrNoGitBash
}

// FindWSL locates wsl.exe, which runs bash inside the Windows Subsystem for Linux.
func FindWSL() (Shell, error) {
	if p, err := exec.LookPath("wsl.exe"); err == nil && !hidden("wsl") {
		return Shell{Kind: KindWSL, Path: p}, nil
	}
	return Shell{}, ErrNoWSL
}
