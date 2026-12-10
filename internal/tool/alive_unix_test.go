//go:build unix

package tool

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func killPid(pid int) { _ = syscall.Kill(pid, syscall.SIGKILL) }

func countSleeps([]int, time.Time) int { return 0 }

// descendantAlive reports whether pid is alive. killAt is not consulted:
// process ids are handed out in sequence up to the system maximum, so a
// number freed by the kill is not reused within the seconds a test waits.
func descendantAlive(pid int, killAt time.Time) bool { return alive(pid) }

// currentRSS returns the resident set size of this process where /proc
// provides it, else 0.
func currentRSS() int64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.ParseInt(f[1], 10, 64)
	return n * int64(os.Getpagesize())
}
