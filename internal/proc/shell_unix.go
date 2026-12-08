//go:build unix

package proc

import "os/exec"

func findShell() (Shell, error) {
	for _, name := range []string{"bash", "sh"} {
		if p, err := exec.LookPath(name); err == nil {
			return Shell{Kind: KindPOSIX, Path: p}, nil
		}
	}
	return Shell{Kind: KindPOSIX, Path: "/bin/sh"}, nil
}

func powershellPath() string { return "" }

// FindGitBash locates the bash of Git for Windows; it exists only on Windows.
func FindGitBash() (Shell, error) { return Shell{}, ErrNoGitBash }

// FindWSL locates wsl.exe; it exists only on Windows.
func FindWSL() (Shell, error) { return Shell{}, ErrNoWSL }
