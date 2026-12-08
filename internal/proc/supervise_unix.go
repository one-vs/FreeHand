//go:build unix

package proc

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// supervised rewrites cmd to run under Supervisor.
func supervised(cmd *exec.Cmd) {
	if Supervisor == "" {
		return
	}
	args := append([]string{Supervisor, GroupCommand, strconv.Itoa(os.Getpid()), cmd.Path}, cmd.Args...)
	cmd.Path, cmd.Args = Supervisor, args
}

// Supervise is `freehand __group <harness pid> <path> <argv...>`: it runs the
// program in its own process group (whose leader it is), passes its exit
// status on, and if the harness dies first kills the whole group.
func Supervise(args []string) int {
	parent, err := strconv.Atoi(firstOr(args, ""))
	if len(args) < 3 || err != nil {
		fmt.Fprintln(os.Stderr, "usage: freehand __group HARNESS_PID PATH ARGV0 [ARG...]")
		return 2
	}
	args = args[1:]
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	cmd := &exec.Cmd{Path: args[0], Args: args[1:], Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 127
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	orphaned := func() bool { return os.Getppid() != parent }
	killGroup := func() { _ = syscall.Kill(-os.Getpid(), syscall.SIGKILL) }
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if ws.Signaled() {
				signal.Reset()
				_ = syscall.Kill(os.Getpid(), ws.Signal())
				time.Sleep(100 * time.Millisecond)
				return 128 + int(ws.Signal())
			}
			return cmd.ProcessState.ExitCode()
		case <-sigs: // the harness dying (Pdeathsig), or a stray signal, which is not passed on
			if orphaned() {
				killGroup()
			}
		case <-tick.C:
			if orphaned() {
				killGroup()
			}
		}
	}
}

func firstOr(s []string, def string) string {
	if len(s) == 0 {
		return def
	}
	return s[0]
}
