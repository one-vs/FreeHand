//go:build linux

package sandbox

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"testing"
	"time"
)

// The host protocol on its own: output and exit of a command, then a kill
// of a sleeping one, then a clean end when stdin closes.
func TestServeHost(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() { done <- ServeHost(inR, outW, os.Stderr); outW.Close() }()
	enc := json.NewEncoder(inW)
	replies := make(chan message, 16)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m message
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				replies <- m
			}
		}
		close(replies)
	}()
	next := func() message {
		select {
		case m := <-replies:
			return m
		case <-time.After(10 * time.Second):
			t.Fatal("no reply")
		}
		return message{}
	}
	if m := next(); m.Op != "ready" || m.PID != os.Getpid() {
		t.Fatalf("first reply %+v", m)
	}
	_ = enc.Encode(message{Op: "exec", ID: 1, Run: "label1", Argv: []string{"sh", "-c", "echo hi; exit 3"}})
	var out []byte
	for {
		m := next()
		if m.Op == "out" {
			out = append(out, m.Data...)
			continue
		}
		if m.Op != "exit" || m.Code != 3 || m.Killed || string(out) != "hi\n" {
			t.Fatalf("exit %+v, output %q", m, out)
		}
		break
	}
	_ = enc.Encode(message{Op: "exec", ID: 2, Run: "label2", Argv: []string{"sh", "-c", "sleep 100 & sleep 100", "sh", "label2"}})
	time.Sleep(200 * time.Millisecond)
	t0 := time.Now()
	_ = enc.Encode(message{Op: "kill", ID: 2})
	if m := next(); m.Op != "exit" || !m.Killed {
		t.Fatalf("kill: %+v", m)
	}
	t.Logf("kill took %v", time.Since(t0))
	if pids := scanLabel("label2"); len(pids) > 0 {
		t.Errorf("left %v", pids)
	}
	inW.Close()
	if code := <-done; code != 0 {
		t.Errorf("host exit %d", code)
	}
}
