//go:build unix && !linux

package proc

import "syscall"

func deathSignal(*syscall.SysProcAttr) {}
