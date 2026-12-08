package sandbox

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// killTimeout bounds one kill request.
const killTimeout = 5 * time.Second

// control is a long-lived shell in the distribution that kills runs on
// request, so cancelling does not depend on starting a new wsl.exe.
type control struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	in     io.WriteCloser
	lines  chan string
	broken bool
}

func startControl(exe string, args []string) (*control, error) {
	cmd := exec.Command(exe, args...)
	cmd.Env = wslEnv()
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &control{cmd: cmd, in: in, lines: make(chan string, 16)}
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			c.lines <- sc.Text()
		}
		close(c.lines)
		_ = cmd.Wait()
	}()
	return c, nil
}

// kill asks the control shell to kill run and waits for its answer. An
// error means the control shell is unusable; it is then stopped.
func (c *control) kill(run, info string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken {
		return errors.New("control shell stopped")
	}
	if _, err := io.WriteString(c.in, info+" "+run+"\n"); err != nil {
		c.stopLocked()
		return err
	}
	t := time.NewTimer(killTimeout)
	defer t.Stop()
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				c.stopLocked()
				return errors.New("control shell exited")
			}
			if strings.TrimSpace(line) == "done "+run {
				return nil
			}
		case <-t.C:
			c.stopLocked()
			return errors.New("control shell timed out")
		}
	}
}

func (c *control) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
}

func (c *control) stopLocked() {
	if c.broken {
		return
	}
	c.broken = true
	_ = c.in.Close()
	_ = c.cmd.Process.Kill()
}

// kill kills every process of the run labelled run in the distribution,
// through the control shell when it works and a new wsl.exe otherwise.
func (w *WSL) kill(run, info string) {
	w.mu.Lock()
	c := w.ctl
	w.mu.Unlock()
	if c != nil && c.kill(run, info) == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
	defer cancel()
	_, _ = w.output(ctx, "sh", "-c", killScript, "sh", info, run)
}
