//go:build !windows

package main

import (
	"bufio"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), ioctlGetTermios)
	return err == nil
}

// readHidden reads a line from the terminal without echoing it.
func readHidden(f *os.File) (string, error) {
	fd := int(f.Fd())
	if t, err := unix.IoctlGetTermios(fd, ioctlGetTermios); err == nil {
		old := *t
		t.Lflag &^= unix.ECHO
		_ = unix.IoctlSetTermios(fd, ioctlSetTermios, t)
		defer func() { _ = unix.IoctlSetTermios(fd, ioctlSetTermios, &old) }()
	}
	line, err := bufio.NewReader(f).ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}
