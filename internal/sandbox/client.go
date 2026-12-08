package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// DefaultMaxParallel bounds the sandboxes one host runs at a time.
const DefaultMaxParallel = 16

// hostConn is one running sandbox host: a single wsl.exe for a
// distribution, shared by every WSL executor of this process.
type hostConn struct {
	key  string
	cmd  *exec.Cmd
	sem  chan struct{}
	refs int // guarded by hostsMu

	wmu sync.Mutex
	in  io.WriteCloser

	ready    chan struct{}
	info     message
	done     chan struct{} // closed when the host has exited
	stderr   tailBuffer
	mu       sync.Mutex
	nextID   uint64
	pending  map[uint64]*pendingReq
	deadErr  error
	stopping bool
}

type pendingReq struct {
	out io.Writer // output of an exec; nil for other requests
	res chan message
}

var (
	hostsMu sync.Mutex
	// hosts holds the running hosts by the lower-case name of their
	// distribution; defaultDistro is that name for the default one, once a
	// host has said it.
	hosts         = map[string]*hostConn{}
	defaultDistro string
)

// hostStartTimeout bounds the start of a host, including a cold VM boot.
const hostStartTimeout = 90 * time.Second

// acquireHost returns the running host for distro ("" for the default one),
// starting one when there is none or the previous one has exited: one host per
// distribution, whether it is named or the default.
func acquireHost(ctx context.Context, exe, distro, binary string, maxParallel int) (*hostConn, error) {
	hostsMu.Lock()
	defer hostsMu.Unlock()
	key := strings.ToLower(distro)
	if key == "" {
		key = defaultDistro
	}
	if h := hosts[key]; h != nil && key != "" {
		if h.err() == nil {
			h.refs++
			return h, nil
		}
		delete(hosts, key)
	}
	h, err := startHost(ctx, exe, distro, binary, maxParallel)
	if err != nil {
		return nil, err
	}
	name := strings.ToLower(h.info.Distro)
	if name == "" {
		name = strings.ToLower(distro)
	}
	if distro == "" {
		defaultDistro = name
	}
	if old := hosts[name]; old != nil && old.err() == nil {
		h.stop() // the default distribution is one that already has a host
		old.refs++
		return old, nil
	}
	h.key = name
	h.refs = 1
	hosts[name] = h
	return h, nil
}

// releaseHost drops one reference; the last one stops the host by closing
// its stdin, so wsl.exe ends on its own.
func releaseHost(h *hostConn) {
	hostsMu.Lock()
	h.refs--
	last := h.refs <= 0
	if last && hosts[h.key] == h {
		delete(hosts, h.key)
	}
	hostsMu.Unlock()
	if last {
		h.stop()
	}
}

func startHost(ctx context.Context, exe, distro, binary string, maxParallel int) (*hostConn, error) {
	if maxParallel <= 0 {
		maxParallel = DefaultMaxParallel
	}
	var args []string
	if distro != "" {
		args = append(args, "-d", distro)
	}
	args = append(args, "--cd", "/", "-e", binary, HostCommand)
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
	h := &hostConn{cmd: cmd, in: in, sem: make(chan struct{}, maxParallel),
		ready: make(chan struct{}), done: make(chan struct{}), pending: map[uint64]*pendingReq{}}
	cmd.Stderr = &h.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go h.read(out)
	t := time.NewTimer(hostStartTimeout)
	defer t.Stop()
	select {
	case <-h.ready:
		return h, nil
	case <-h.done:
		return nil, h.err()
	case <-ctx.Done():
		h.stop()
		return nil, ctx.Err()
	case <-t.C:
		h.stop()
		return nil, fmt.Errorf("wsl: sandbox host did not start in %v: %s", hostStartTimeout, h.stderr.String())
	}
}

// read dispatches the host's replies until it exits, then fails every
// request still waiting.
func (h *hostConn) read(out io.Reader) {
	r := bufio.NewReaderSize(out, 1<<16)
	readyOnce := false
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m message
			if json.Unmarshal(line, &m) == nil {
				switch m.Op {
				case "ready":
					if !readyOnce {
						readyOnce = true
						h.info = m
						close(h.ready)
					}
				case "out":
					h.mu.Lock()
					p := h.pending[m.ID]
					h.mu.Unlock()
					if p != nil && p.out != nil {
						_, _ = p.out.Write(m.Data)
					}
				case "exit", "result":
					h.mu.Lock()
					p := h.pending[m.ID]
					delete(h.pending, m.ID)
					h.mu.Unlock()
					if p != nil {
						p.res <- m
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	werr := h.cmd.Wait()
	h.mu.Lock()
	if h.stopping {
		h.deadErr = errors.New("wsl: sandbox host stopped")
	} else {
		h.deadErr = fmt.Errorf("wsl: sandbox host exited (%v): %s", werr, strings.TrimSpace(h.stderr.String()))
	}
	pend := h.pending
	h.pending = map[uint64]*pendingReq{}
	h.mu.Unlock()
	for _, p := range pend {
		p.res <- message{Op: "exit", Code: -1, Error: h.deadErr.Error()}
	}
	close(h.done)
}

// err is why the host is unusable; nil while it runs.
func (h *hostConn) err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deadErr
}

// request sends m with a fresh id and returns the channel its reply comes
// on; out receives exec output.
func (h *hostConn) request(m message, out io.Writer) (uint64, chan message, error) {
	p := &pendingReq{out: out, res: make(chan message, 1)}
	h.mu.Lock()
	if h.deadErr != nil {
		err := h.deadErr
		h.mu.Unlock()
		return 0, nil, err
	}
	h.nextID++
	m.ID = h.nextID
	h.pending[m.ID] = p
	h.mu.Unlock()
	if err := h.send(m); err != nil {
		h.mu.Lock()
		delete(h.pending, m.ID)
		h.mu.Unlock()
		return 0, nil, fmt.Errorf("wsl: sandbox host: %v", err)
	}
	return m.ID, p.res, nil
}

func (h *hostConn) send(m message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_, err = h.in.Write(append(b, '\n'))
	return err
}

// call sends m and waits for its reply.
func (h *hostConn) call(ctx context.Context, m message) (message, error) {
	_, res, err := h.request(m, nil)
	if err != nil {
		return message{}, err
	}
	select {
	case r := <-res:
		if r.Op == "exit" && r.Error != "" {
			return r, errors.New(r.Error)
		}
		return r, nil
	case <-ctx.Done():
		return message{}, ctx.Err()
	}
}

// stop closes the host's stdin; the host kills what it runs and exits, and
// wsl.exe with it. wsl.exe is killed only when that does not happen.
func (h *hostConn) stop() {
	h.mu.Lock()
	h.stopping = true
	h.mu.Unlock()
	h.wmu.Lock()
	_ = h.in.Close()
	h.wmu.Unlock()
	select {
	case <-h.done:
	case <-time.After(15 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
	}
}

// tailBuffer keeps the last few KB written to it.
type tailBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
