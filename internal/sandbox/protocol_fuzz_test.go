package sandbox

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// FuzzHostReplies: whatever the sandbox host writes on its stdout, the harness
// side reads it to the end without a panic, closes ready once at the first
// "ready", gives the exec output of an id to that id's writer until its exit,
// and answers every waiting request exactly once: with the host's reply, or
// with the host's death when none came.
func FuzzHostReplies(f *testing.F) {
	f.Add([]byte(`{"op":"ready","distro":"Ubuntu","home":"/home/u","pid":42}` + "\n" +
		`{"op":"out","id":1,"data":"aGVsbG8K"}` + "\n" + `{"op":"exit","id":1,"code":0,"killed":false}` + "\n" +
		`{"op":"result","id":2,"code":0,"pids":[3,4]}` + "\n"))
	f.Add([]byte(`{"op":"ready"}` + "\n" + `{"op":"ready","distro":"Other"}` + "\n"))
	f.Add([]byte(`{"op":"exit","id":1,"code":137,"killed":true}` + "\n" + `{"op":"out","id":1,"data":"bGF0ZQ=="}` + "\n" +
		`{"op":"exit","id":1,"code":0}`))
	f.Add([]byte(`{"op":"result","id":2,"code":101,"error":"no bwrap"}` + "\r\n" + `not json` + "\n" + `{"op":"out","id":2,"data":"!!"}`))
	f.Add([]byte(`{"op":"out","id":18446744073709551615,"data":""}` + "\n" + `   ` + "\n"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, in []byte) {
		out := &bytes.Buffer{}
		// a host that was never started: Wait reports "not started" at once
		h := &hostConn{cmd: &exec.Cmd{}, ready: make(chan struct{}),
			done: make(chan struct{}), pending: map[uint64]*pendingReq{
				1: {out: out, res: make(chan message, 1)},
				2: {res: make(chan message, 1)},
			}}
		res1, res2 := h.pending[1].res, h.pending[2].res

		// what the replies promise, line by line
		var (
			wantOut   bytes.Buffer
			ready     *message
			replies   = map[uint64]*message{}
			remaining = map[uint64]bool{1: true, 2: true}
		)
		lines := strings.SplitAfter(string(in), "\n")
		for _, line := range lines {
			if len(bytes.TrimSpace([]byte(line))) == 0 {
				continue
			}
			var m message
			if json.Unmarshal([]byte(line), &m) != nil {
				continue
			}
			switch m.Op {
			case "ready":
				if ready == nil {
					ready = &m
				}
			case "out":
				if m.ID == 1 && remaining[1] {
					wantOut.Write(m.Data)
				}
			case "exit", "result":
				if remaining[m.ID] {
					delete(remaining, m.ID)
					replies[m.ID] = &m
				}
			}
		}

		finished := make(chan struct{})
		go func() { h.read(bytes.NewReader(in)); close(finished) }()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Fatal("the reader did not finish")
		}
		select {
		case <-h.done:
		default:
			t.Fatal("done is not closed after the host's output ended")
		}
		select {
		case <-h.ready:
			if ready == nil {
				t.Fatal("ready closed without a ready message")
			}
			if h.info.Distro != ready.Distro || h.info.PID != ready.PID {
				t.Fatalf("host info %+v, first ready %+v", h.info, *ready)
			}
		default:
			if ready != nil {
				t.Fatal("ready message not seen")
			}
		}
		if h.err() == nil {
			t.Fatal("no error for a host whose output ended")
		}
		if !bytes.Equal(out.Bytes(), wantOut.Bytes()) {
			t.Fatalf("exec output %q, want %q", out.Bytes(), wantOut.Bytes())
		}
		for id, res := range map[uint64]chan message{1: res1, 2: res2} {
			var got message
			select {
			case got = <-res:
			default:
				t.Fatalf("request %d got no answer", id)
			}
			select {
			case extra := <-res:
				t.Fatalf("request %d answered twice: %+v", id, extra)
			default:
			}
			if want := replies[id]; want != nil {
				if got.Op != want.Op || got.Code != want.Code || got.Error != want.Error || got.Killed != want.Killed {
					t.Fatalf("request %d: got %+v, want %+v", id, got, *want)
				}
			} else if got.Op != "exit" || got.Code != -1 || got.Error == "" {
				t.Fatalf("request %d without a reply: got %+v, want the host's death", id, got)
			}
		}
		if len(h.pending) != 0 {
			t.Fatalf("%d requests still pending", len(h.pending))
		}
	})
}

// FuzzDistroPath: a worktree path maps to an absolute Linux path or an error;
// a drive path lands under /mnt/<lower-case drive letter> with no backslash.
func FuzzDistroPath(f *testing.F) {
	for _, s := range []string{`C:\Users\x\repo`, `c:`, `D:/a/b/`, `\\wsl$\Ubuntu\home\u`, `\\wsl.localhost\Debian`,
		`\\?\UNC\wsl$\U\x`, `/home/u`, `relative\path`, ``} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		got, distro, err := DistroPath(p)
		if err != nil {
			if got != "" || distro != "" {
				t.Fatalf("error with a result: %q %q", got, distro)
			}
			return
		}
		if !strings.HasPrefix(got, "/") {
			t.Fatalf("DistroPath(%q) = %q, not absolute", p, got)
		}
		if len(p) >= 2 && p[1] == ':' && isLetter(p[0]) {
			want := "/mnt/" + strings.ToLower(p[:1])
			if got != want && !strings.HasPrefix(got, want+"/") || strings.Contains(got, `\`) || distro != "" {
				t.Fatalf("DistroPath(%q) = %q %q", p, got, distro)
			}
		}
	})
}
