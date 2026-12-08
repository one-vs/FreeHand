package workbench

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// A terminal is a shell on a pseudo-terminal that the person types into from
// the page. Nothing it reads or prints goes to a model.

const (
	maxTerminals   = 12
	terminalBuffer = 1_000_000 // characters kept of a terminal's output
	inputLimit     = 65536
)

// pty is a running shell on a pseudo-terminal.
type pty interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(rows, cols int) error
	// Wait blocks until the shell exits and returns its exit status.
	Wait() int
	// Hangup ends the shell and what runs in it; it returns once they are gone or killed.
	Hangup()
	// Release frees the pseudo-terminal after the shell has exited.
	Release()
}

// Terminal is one shell the person opened in a conversation's working folder.
type Terminal struct {
	id, owner, cwd, name string
	started              float64
	p                    pty

	mu      sync.Mutex
	out     []rune
	offset  int
	exit    *int
	pending []byte
	done    chan struct{}
	writeMu sync.Mutex
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func startTerminal(shell []string, cwd, owner string, now time.Time) (*Terminal, error) {
	p, err := startPTY(shell, cwd, 30, 100)
	if err != nil {
		return nil, err
	}
	t := &Terminal{id: newID(), owner: owner, cwd: cwd, p: p,
		started: float64(now.UnixNano()) / 1e9, done: make(chan struct{})}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 16384)
		for {
			n, err := p.Read(buf)
			if n > 0 {
				t.append(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		code := p.Wait()
		t.mu.Lock()
		t.exit = &code
		t.mu.Unlock()
		p.Release()
		<-readDone
		t.mu.Lock()
		if len(t.pending) > 0 {
			t.out = append(t.out, []rune(string(t.pending))...)
			t.pending = nil
		}
		t.mu.Unlock()
		close(t.done)
	}()
	return t, nil
}

// append adds output, holding back an incomplete UTF-8 sequence at the end.
func (t *Terminal) append(b []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	data := append(t.pending, b...)
	cut := len(data)
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				cut = i
			}
			break
		}
	}
	t.pending = append([]byte(nil), data[cut:]...)
	t.out = append(t.out, []rune(strings.ToValidUTF8(string(data[:cut]), "�"))...)
	if over := len(t.out) - terminalBuffer; over > 0 {
		t.out = append([]rune(nil), t.out[over:]...)
		t.offset += over
	}
}

// Running reports whether the shell has not exited.
func (t *Terminal) Running() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exit == nil
}

// Read is the terminal's state with the output after character position after.
func (t *Terminal) Read(after int) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	from := max(0, after-t.offset)
	if from > len(t.out) {
		from = len(t.out)
	}
	var exit any
	if t.exit != nil {
		exit = *t.exit
	}
	return map[string]any{"id": t.id, "cwd": t.cwd, "owner": t.owner, "started": t.started, "name": t.name,
		"output": string(t.out[from:]), "reset": after < t.offset, "cursor": t.offset + len(t.out), "exit": exit}
}

// Write sends text as typed input.
func (t *Terminal) Write(text string) {
	require(t.Running(), "This terminal has exited. Start a new terminal.")
	data := []byte(text)
	require(len(data) <= inputLimit, "Terminal input is limited to 64 KB.")
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	result := make(chan error, 1)
	go func() {
		for len(data) > 0 {
			n, err := t.p.Write(data)
			if err != nil {
				result <- err
				return
			}
			data = data[n:]
		}
		result <- nil
	}()
	select {
	case err := <-result:
		require(err == nil, "This terminal has closed.")
	case <-time.After(2 * time.Second):
		panic(Fail(400, "Terminal input is blocked; only part of the paste may have been accepted."))
	}
}

// Resize sets the terminal's size, clamped to 2–200 rows and 10–500 columns.
func (t *Terminal) Resize(rows, cols int) {
	if t.Running() {
		_ = t.p.Resize(max(2, min(rows, 200)), max(10, min(cols, 500)))
	}
}

// Close ends the shell and waits until it is gone.
func (t *Terminal) Close() {
	if t.Running() {
		t.p.Hangup()
	}
	select {
	case <-t.done:
	case <-time.After(5 * time.Second):
	}
}

func (w *Workbench) listTerminals() []*Terminal {
	w.termMu.Lock()
	defer w.termMu.Unlock()
	out := make([]*Terminal, 0, len(w.order))
	for _, id := range w.order {
		if t := w.terminals[id]; t != nil {
			out = append(out, t)
		}
	}
	return out
}

// TerminalsRunning reports whether any terminal's shell is still running.
func (w *Workbench) TerminalsRunning() bool {
	for _, t := range w.listTerminals() {
		if t.Running() {
			return true
		}
	}
	return false
}

// TerminalsOf returns how many terminals belong to the conversation owner.
func (w *Workbench) TerminalsOf(owner string) int {
	n := 0
	for _, t := range w.listTerminals() {
		if t.owner == owner {
			n++
		}
	}
	return n
}

// CloseTerminalsOf ends and forgets the terminals of the conversation owner.
func (w *Workbench) CloseTerminalsOf(owner string) {
	for _, t := range w.listTerminals() {
		if t.owner == owner {
			t.Close()
			w.forget(t.id)
		}
	}
}

func (w *Workbench) forget(id string) {
	w.termMu.Lock()
	defer w.termMu.Unlock()
	delete(w.terminals, id)
	for i, x := range w.order {
		if x == id {
			w.order = append(w.order[:i], w.order[i+1:]...)
			break
		}
	}
}

func (w *Workbench) terminal(s Session, cwd string, data map[string]any) any {
	op := str(data, "action")
	if op == "start" {
		w.termMu.Lock()
		n := len(w.terminals)
		w.termMu.Unlock()
		require(n < maxTerminals, "Close a terminal before opening another (maximum 12).", http.StatusConflict)
		command, isStr := data["command"].(string)
		require(data["command"] == nil || (isStr && utf8.RuneCountInString(command) <= 4000),
			"A script is one command line of up to 4000 characters.")
		t, err := startTerminal(w.opt.Shell, cwd, s.ID, w.opt.Now())
		if err != nil {
			panic(Fail(400, "Could not start a terminal: %v", err))
		}
		if name, ok := data["name"].(string); ok {
			t.name = firstRunes(name, 60)
		}
		w.termMu.Lock()
		w.terminals[t.id] = t
		w.order = append(w.order, t.id)
		w.termMu.Unlock()
		if command != "" {
			t.Write(strings.TrimSpace(command) + "\r")
		}
		return t.Read(0)
	}
	w.termMu.Lock()
	t := w.terminals[str(data, "id")]
	w.termMu.Unlock()
	require(t != nil && t.owner == s.ID, "No such terminal in this session.", http.StatusNotFound)
	switch op {
	case "input":
		text, ok := data["text"].(string)
		require(ok, "Terminal input must be text.")
		t.Write(text)
	case "resize":
		t.Resize(intOrDefault(data, "rows", 30), intOrDefault(data, "cols", 100))
	case "close":
		t.Close()
		w.forget(t.id)
	default:
		panic(Fail(400, "Unknown terminal operation."))
	}
	return map[string]any{"ok": true}
}

func intOrDefault(data map[string]any, key string, def int) int {
	v, present := data[key]
	if !present {
		return def
	}
	n, ok := intValue(v, false)
	require(ok && v != nil, "Expected a number.")
	return n
}
