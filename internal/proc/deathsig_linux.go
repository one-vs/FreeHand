//go:build linux

package proc

import "syscall"

// deathSignal asks the kernel to signal the supervisor when the harness dies.
func deathSignal(a *syscall.SysProcAttr) {
	if Supervisor != "" {
		a.Pdeathsig = syscall.SIGTERM
	}
}
