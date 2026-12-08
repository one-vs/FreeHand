//go:build !windows

package workbench

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	cpty "github.com/creack/pty"
)

type unixPTY struct {
	f    *os.File
	cmd  *exec.Cmd
	done chan struct{}
}

func defaultShell() []string {
	sh := os.Getenv("SHELL")
	if sh == "" {
		sh = "/bin/bash"
		if _, err := os.Stat(sh); err != nil {
			sh = "/bin/sh"
		}
	}
	return []string{sh, "-i"}
}

// startPTY runs shell in a new session whose controlling terminal is a new pty.
func startPTY(shell []string, cwd string, rows, cols int) (pty, error) {
	if len(shell) == 0 {
		shell = defaultShell()
	}
	cmd := exec.Command(shell[0], shell[1:]...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	f, err := cpty.StartWithSize(cmd, &cpty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if err != nil {
		return nil, err
	}
	return &unixPTY{f: f, cmd: cmd, done: make(chan struct{})}, nil
}

func (p *unixPTY) Read(b []byte) (int, error) {
	n, err := p.f.Read(b)
	if err != nil && errors.Is(err, syscall.EIO) {
		err = os.ErrClosed // the shell side of the pty has closed
	}
	return n, err
}

func (p *unixPTY) Write(b []byte) (int, error) { return p.f.Write(b) }

func (p *unixPTY) Resize(rows, cols int) error {
	if err := cpty.Setsize(p.f, &cpty.Winsize{Rows: uint16(rows), Cols: uint16(cols)}); err != nil {
		return err
	}
	return syscall.Kill(-p.cmd.Process.Pid, syscall.SIGWINCH)
}

func (p *unixPTY) Wait() int {
	err := p.cmd.Wait()
	close(p.done)
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return -int(ws.Signal())
		}
		return exit.ExitCode()
	}
	return -1
}

func (p *unixPTY) Hangup() {
	pid := p.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGHUP)
	select {
	case <-p.done:
		return
	case <-time.After(2 * time.Second):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
}

func (p *unixPTY) Release() {
	// The pty stays open until its output has been read; the reader stops at
	// EIO once the shell and its children have closed their side.
	go func() {
		time.Sleep(2 * time.Second)
		_ = p.f.Close()
	}()
}
