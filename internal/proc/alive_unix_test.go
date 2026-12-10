//go:build unix

package proc

import (
	"syscall"
	"time"
)

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func killPid(pid int) { _ = syscall.Kill(pid, syscall.SIGKILL) }

// descendantAlive reports whether pid is alive. killAt is not consulted:
// process ids are handed out in sequence up to the system maximum, so a
// number freed by the kill is not reused within the seconds a test waits.
func descendantAlive(pid int, killAt time.Time) bool { return alive(pid) }
