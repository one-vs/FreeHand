//go:build unix && !linux

package proc

import (
	"os"
	"runtime"
	"syscall"
)

// RSS is this process's peak resident memory in bytes (the current size is
// not available without cgo here).
func RSS() (uint64, error) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, err
	}
	n := uint64(ru.Maxrss)
	if runtime.GOOS != "darwin" {
		n *= 1024 // kilobytes elsewhere, bytes on macOS
	}
	return n, nil
}

// Handles is how many file descriptors this process holds.
func Handles() (int, error) {
	ents, err := os.ReadDir("/dev/fd")
	if err != nil {
		return 0, err
	}
	return len(ents) - 1, nil
}
