package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/control/controltest"
)

// TestPanicInTurnEndsOnlyThatTurn: a panic inside one session's turn ends that
// turn with an error and leaves the session usable; a turn of another session
// running at the same time ends normally.
func TestPanicInTurnEndsOnlyThatTurn(t *testing.T) {
	e, project := setup(t, controltest.Step{Command: "echo one"}, controltest.Step{Command: "echo two"},
		controltest.Step{Text: "done"}, controltest.Step{Text: "again"})
	bad, good := open(t, project), open(t, project)
	if err := bad.Edit(func(a *agent.Agent) error {
		a.PreBash = func(context.Context, string) string { panic("hook exploded") }
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	subBad, _, _, _ := bad.Events.Subscribe(nil)
	defer subBad.Close()
	subGood, _, _, _ := good.Events.Subscribe(nil)
	defer subGood.Close()
	if _, err := bad.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	for e.Count() < 1 { // the first step (a command) goes to the panicking session
		time.Sleep(time.Millisecond)
	}
	if _, err := good.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	seen := gather(t, subBad, "idle")
	var end Event
	for _, ev := range seen {
		if ev.Type() == "turn_end" {
			end = ev
		}
	}
	if end == nil || end["status"] != "error" || !strings.Contains(end["summary"].(string), "hook exploded") {
		t.Fatalf("turn_end of the panicking turn: %v (%v)", end, types(seen))
	}
	goodSeen := gather(t, subGood, "idle")
	for _, ev := range goodSeen {
		if ev.Type() == "turn_end" && ev["status"] == "error" {
			t.Fatalf("the neighbour's turn failed: %v", ev)
		}
	}
	if bad.Busy() {
		t.Fatal("the session stays busy")
	}
	// the session still runs turns
	if err := bad.Edit(func(a *agent.Agent) error { a.PreBash = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Send("again", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	gather(t, subBad, "idle")
}

// TestPanicInActorCommandIsAnError: a command that panics on the actor comes
// back as an error and the actor keeps serving.
func TestPanicInActorCommandIsAnError(t *testing.T) {
	_, project := setup(t)
	s := open(t, project)
	err := s.Edit(func(*agent.Agent) error { panic("bad edit") })
	if err == nil || !strings.Contains(err.Error(), "bad edit") {
		t.Fatalf("edit: %v", err)
	}
	if err := s.Edit(func(*agent.Agent) error { return nil }); err != nil {
		t.Fatalf("the actor stopped: %v", err)
	}
	// a function posted by a turn that panics: the session reports it and goes idle
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	s.mu.Lock()
	s.busy = true
	s.mu.Unlock()
	s.post(func() { panic("bad post") })
	seen := gather(t, sub, "idle")
	if types(seen)[0] != "error" || s.Busy() {
		t.Fatalf("events %v busy %v", types(seen), s.Busy())
	}
}
