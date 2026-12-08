//go:build unix

package proc

import (
	"os"
	"os/exec"
	"syscall"
)

type group struct{}

func (g *group) start(cmd *exec.Cmd) error {
	supervised(cmd)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	deathSignal(cmd.SysProcAttr)
	return cmd.Start()
}

func (g *group) kill(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

func (g *group) release(bool) {}

func exitStatus(st *os.ProcessState) int {
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return st.ExitCode()
}
