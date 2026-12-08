//go:build linux

package sandbox

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// host is the sandbox host's state: the commands it is running.
type host struct {
	wmu sync.Mutex
	enc *json.Encoder

	mu   sync.Mutex
	runs map[uint64]*hostRun
	wg   sync.WaitGroup
}

type hostRun struct {
	label string

	mu      sync.Mutex
	pid     int // process group of the command once started
	killed  bool
	stopped bool // the command has been waited for
}

// ServeHost runs the sandbox host on in/out until in is closed, then kills
// every command still running and returns the exit status.
func ServeHost(in io.Reader, out io.Writer, errw io.Writer) int {
	h := &host{enc: json.NewEncoder(out), runs: map[uint64]*hostRun{}}
	home, _ := os.UserHomeDir()
	h.send(message{Op: "ready", Distro: os.Getenv("WSL_DISTRO_NAME"), Home: home, PID: os.Getpid()})
	r := bufio.NewReaderSize(in, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m message
			if jerr := json.Unmarshal(line, &m); jerr != nil {
				fmt.Fprintf(errw, "sandbox-host: bad request: %v\n", jerr)
			} else {
				h.handle(m)
			}
		}
		if err != nil {
			break
		}
	}
	h.mu.Lock()
	for _, run := range h.runs {
		go run.kill()
	}
	h.mu.Unlock()
	h.wg.Wait()
	return 0
}

func (h *host) send(m message) {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_ = h.enc.Encode(m)
}

func (h *host) handle(m message) {
	switch m.Op {
	case "exec":
		run := &hostRun{label: m.Run}
		h.mu.Lock()
		h.runs[m.ID] = run
		h.mu.Unlock()
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.exec(m, run)
			h.mu.Lock()
			delete(h.runs, m.ID)
			h.mu.Unlock()
		}()
	case "kill":
		h.mu.Lock()
		run := h.runs[m.ID]
		h.mu.Unlock()
		if run != nil {
			go run.kill()
		}
	case "probe":
		go func() {
			code, msg := probe(m.Worktree, m.Mode)
			h.send(message{Op: "result", ID: m.ID, Code: code, Error: msg})
		}()
	case "scan":
		go func() { h.send(message{Op: "result", ID: m.ID, PIDs: scanLabel(m.Run)}) }()
	}
}

// exec runs one command in its own process group, streams its combined
// output and reports its exit.
func (h *host) exec(m message, run *hostRun) {
	if len(m.Argv) == 0 {
		h.send(message{Op: "exit", ID: m.ID, Code: -1, Error: "empty command"})
		return
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		h.send(message{Op: "exit", ID: m.ID, Code: -1, Error: err.Error()})
		return
	}
	cmd := exec.Command(m.Argv[0], m.Argv[1:]...)
	cmd.Dir = "/"
	cmd.Stdout = pw
	cmd.Stderr = pw
	// Its own process group so one signal reaches the whole tree; it also
	// dies with the host so a crashed host leaves no sandboxes behind.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	run.mu.Lock()
	err = cmd.Start()
	if err == nil {
		run.pid = cmd.Process.Pid
	}
	killNow := run.killed
	run.mu.Unlock()
	pw.Close()
	if err != nil {
		pr.Close()
		h.send(message{Op: "exit", ID: m.ID, Code: -1, Error: err.Error()})
		return
	}
	if killNow {
		go run.kill()
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 32<<10)
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				h.send(message{Op: "out", ID: m.ID, Data: append([]byte(nil), buf[:n]...)})
			}
			if err != nil {
				return
			}
		}
	}()
	var timer *time.Timer
	if m.TimeoutMS > 0 {
		timer = time.AfterFunc(time.Duration(m.TimeoutMS)*time.Millisecond, run.kill)
	}
	werr := cmd.Wait()
	if timer != nil {
		timer.Stop()
	}
	run.mu.Lock()
	run.stopped = true
	killed := run.killed
	run.mu.Unlock()
	if killed {
		// Anything that escaped the group still holds the pipe.
		killLabel(run.label)
	}
	<-copied
	pr.Close()
	code := 0
	if werr != nil {
		var ee *exec.ExitError
		if !errors.As(werr, &ee) {
			h.send(message{Op: "exit", ID: m.ID, Code: -1, Killed: killed, Error: werr.Error()})
			return
		}
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
	}
	h.send(message{Op: "exit", ID: m.ID, Code: code, Killed: killed})
}

// kill kills the run's process group and every process carrying its label.
func (r *hostRun) kill() {
	r.mu.Lock()
	if r.killed && r.pid == 0 {
		r.mu.Unlock()
		return
	}
	r.killed = true
	pid, stopped := r.pid, r.stopped
	r.mu.Unlock()
	if pid > 0 && !stopped {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	killLabel(r.label)
}

// killLabel kills every process carrying label until none is left.
func killLabel(label string) {
	if label == "" {
		return
	}
	for i := 0; i < 20; i++ {
		pids := scanLabel(label)
		if len(pids) == 0 {
			return
		}
		for _, p := range pids {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// scanLabel lists the processes that carry label: in their environment as
// FREEHAND_RUN=label or as a whole argument on their command line.
func scanLabel(label string) []int {
	if label == "" {
		return nil
	}
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	env := []byte(RunEnv + "=" + label)
	arg := []byte(label)
	self := os.Getpid()
	var pids []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		dir := "/proc/" + e.Name()
		if b, err := os.ReadFile(dir + "/environ"); err == nil && hasField(b, env) {
			pids = append(pids, pid)
			continue
		}
		if b, err := os.ReadFile(dir + "/cmdline"); err == nil && hasField(b, arg) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// hasField reports whether the NUL-separated list b contains field.
func hasField(b, field []byte) bool {
	for len(b) > 0 {
		f, rest, _ := bytes.Cut(b, []byte{0})
		if bytes.Equal(f, field) {
			return true
		}
		b = rest
	}
	return false
}

// probe checks the sandbox prerequisites for worktree.
func probe(worktree, mode string) (int, string) {
	if _, err := exec.LookPath("bwrap"); err != nil && mode != "plain" {
		return probeNoBwrap, ""
	}
	if st, err := os.Stat(worktree); err != nil || !st.IsDir() {
		return probeNoWorktree, ""
	}
	if mode == "plain" {
		return 0, ""
	}
	out, err := exec.Command("bwrap", "--unshare-user", "--unshare-pid", "--ro-bind", "/", "/", "true").CombinedOutput()
	if err != nil {
		return probeNoUserns, string(bytes.TrimSpace(out))
	}
	return 0, ""
}
