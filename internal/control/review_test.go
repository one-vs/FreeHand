package control

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/session"
)

// The transcript view is asked for while the model works; the turn goroutine
// owns the agent then, so the view must not read it (run with -race).
func TestTheContextViewDuringATurnDoesNotReadTheAgent(t *testing.T) {
	var script []controltest.Step
	for range 8 {
		script = append(script, controltest.Step{Command: "echo x"})
	}
	script = append(script, controltest.Step{Text: "done"})
	_, project := setup(t, script...)
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(60 * time.Second)
	for {
		if out, err := s.Context(); err == nil && s.Busy() {
			t.Fatalf("the view was read while busy: %d items", len(out["items"].([]map[string]any)))
		}
		select {
		case ev, ok := <-sub.C():
			if !ok {
				t.Fatal("the stream ended")
			}
			if ev.Type() == "idle" {
				if out, err := s.Context(); err != nil || len(out["items"].([]map[string]any)) == 0 {
					t.Fatalf("context when idle: %v %v", out, err)
				}
				return
			}
		case <-deadline:
			t.Fatal("no idle event")
		default:
		}
	}
}

// A shell command of the person and an MCP refresh while the model works
// (run with -race).
func TestAShellCommandAndAnMCPNoteDuringATurn(t *testing.T) {
	hold := make(chan struct{})
	_, project := setup(t, controltest.Step{Command: "echo a", Hold: hold}, controltest.Step{Command: "echo b"},
		controltest.Step{Text: "done"})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	gather(t, sub, "model_call")
	if _, err := s.Shell("echo mine", false); err != nil {
		t.Fatal(err)
	}
	s.SetMCP([]string{"x"}, "<context>\nMCP refreshed.\n</context>")
	close(hold)
	gather(t, sub, "idle")
}

// A message sent while the model works that the model never read is given
// back when the turn stops on a limit, and is not sent with the next message.
func TestASteerMessageTheModelNeverReadIsGivenBackWhenATurnStopsOnALimit(t *testing.T) {
	hold := make(chan struct{})
	e, project := setup(t, controltest.Step{Command: "echo a", Hold: hold}, controltest.Step{Text: "next reply"})
	d, err := session.Create(project, session.CreateOptions{Interactive: true, Web: true})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(d, "config.json")
	var cfg map[string]any
	raw, _ := os.ReadFile(p)
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["max_turns"] = 1
	raw, _ = json.Marshal(cfg)
	_ = os.WriteFile(p, raw, 0o644)
	s, err := Open(d, project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	gather(t, sub, "model_call")
	if r, err := s.Send("also do X", nil, "steer"); err != nil || r != "queued" {
		t.Fatalf("steer: %q %v", r, err)
	}
	close(hold)
	seen := gather(t, sub, "idle")
	var end Event
	for _, ev := range seen {
		if ev.Type() == "turn_end" {
			end = ev
		}
	}
	if end == nil || end["status"] != agent.StatusMaxTurns {
		t.Fatalf("turn_end: %v (%v)", end, types(seen))
	}
	if !strings.Contains(fmt.Sprint(end["not_sent"]), "also do X") {
		t.Errorf("the unread message was not given back: %v", end)
	}
	if _, err := s.Send("hello", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	gather(t, sub, "idle")
	reqs := e.Requests()
	if last := string(reqs[len(reqs)-1]); strings.Contains(last, "also do X") {
		t.Errorf("the message given back went to the model with the next one")
	}
}

// A message stopped before it reached the journal leaves no record behind:
// the records and the journal's messages stay in step.
func TestAMessageStoppedAtOnceLeavesTheRecordsInStepWithTheJournal(t *testing.T) {
	_, project := setup(t, controltest.Step{Text: "hi"})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("first", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	_ = s.Interrupt()
	gather(t, sub, "idle")
	var asked int
	_ = s.do(func() { asked = len(s.asked()) })
	if n := len(session.Messages(s.Dir)); n != asked {
		t.Fatalf("%d records, %d messages in the journal", n, asked)
	}
}
