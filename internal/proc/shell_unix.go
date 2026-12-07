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
