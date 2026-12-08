//go:build windows

package proc

import (
	"fmt"
	"os"
	"os/exec"
)

func supervised(*exec.Cmd) {}

// Supervise is not used on Windows: a command's Job Object dies with the harness.
func Supervise([]string) int {
	fmt.Fprintln(os.Stderr, "freehand __group is not used on Windows")
	return 2
}
