package control

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/session"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m, goleak.IgnoreTopFunction("internal/poll.runtime_pollWait"),
		goleak.IgnoreTopFunction("net/http.(*persistConn).writeLoop"),
		goleak.IgnoreTopFunction("net/http.(*persistConn).readLoop"))
}

func TestEventLogSeqAndReplay(t *testing.T) {
	l := NewEventLog()
	for i := 0; i < 10; i++ {
		if ev := l.Emit(Event{"type": "x", "i": i}); ev.Seq() != int64(i+1) {
			t.Fatalf("seq %d, want %d", ev.Seq(), i+1)
		}
	}
	got, ok := l.ReplayAfter(7)
	if !ok || len(got) != 3 || got[0].Seq() != 8 {
		t.Fatalf("replay after 7: %v %v", got, ok)
	}
	if got, ok := l.ReplayAfter(10); !ok || len(got) != 0 {
		t.Fatalf("replay at the end: %v %v", got, ok)
	}
	if _, ok := l.ReplayAfter(11); ok {
		t.Fatal("a number past the log replays")
	}
	for i := 0; i < BufferSize; i++ {
		l.Emit(Event{"type": "y"})
	}
	if _, ok := l.ReplayAfter(3); ok {
		t.Fatal("events pushed out of the buffer replay")
	}
	if got, ok := l.ReplayAfter(l.Seq() - BufferSize); !ok || len(got) != BufferSize {
		t.Fatalf("the whole buffer: %d %v", len(got), ok)
	}
}

func TestEventLogSubscribersSeeEveryEventInOrder(t *testing.T) {
	l := NewEventLog()
	l.Emit(Event{"type": "before"})
	after := int64(0)
	sub, missed, resumed, seq := l.Subscribe(&after)
	if !resumed || len(missed) != 1 || seq != 1 {
		t.Fatalf("subscribe: %v %v %d", missed, resumed, seq)
	}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				l.Emit(Event{"type": "e"})
			}
		}()
	}
	wg.Wait()
	last := int64(1)
	for i := 0; i < 400; i++ {
		ev := <-sub.C()
		if ev.Seq() != last+1 {
			t.Fatalf("seq %d after %d", ev.Seq(), last)
		}
		last = ev.Seq()
	}
	sub.Close()
	if _, open := <-sub.C(); open {
		t.Fatal("a closed subscription delivers")
	}
}

func TestEventLogDropsASubscriberThatFallsBehind(t *testing.T) {
	l := NewEventLog()
	sub, _, _, _ := l.Subscribe(nil)
	for i := 0; i < subscriberBuffer+1; i++ {
		l.Emit(Event{"type": "e"})
	}
	if l.Subscribers() != 0 {
		t.Fatal("the slow subscriber is still there")
	}
	n := 0
	for range sub.C() {
		n++
	}
	if n != subscriberBuffer {
		t.Fatalf("got %d buffered events", n)
	}
	sub.Close() // closing again is harmless
}

// setup makes a home with a trusted project and a fake engine.
func setup(t *testing.T, script ...controltest.Step) (*controltest.Engine, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("FREEHAND_HOME", filepath.Join(tmp, "home"))
	t.Setenv("OPENAI_API_KEY", "")
	project := filepath.Join(tmp, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	e := &controltest.Engine{Script: script}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	if err := session.SetTrust(project, true); err != nil {
		t.Fatal(err)
	}
	return e, project
}

func open(t *testing.T, project string) *Session {
	t.Helper()
	d, err := session.Create(project, session.CreateOptions{Interactive: true, Web: true})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(d, project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func gather(t *testing.T, sub *Subscription, until string) []Event {
	t.Helper()
	var seen []Event
	deadline := time.After(30 * time.Second)
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				t.Fatalf("the stream ended: %v", types(seen))
			}
			seen = append(seen, ev)
			if ev.Type() == until {
				return seen
			}
		case <-deadline:
			t.Fatalf("no %s event: %v", until, types(seen))
		}
	}
}

func types(evs []Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Type())
	}
	return out
}

func TestATurnRunsAndIsReadBack(t *testing.T) {
	e, project := setup(t, controltest.Step{Command: "echo hi > made.txt && cat made.txt"},
		controltest.Step{Text: "Made **made.txt**."})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if r, err := s.Send("make a file", nil, "steer"); err != nil || r != "started" {
		t.Fatalf("send: %q %v", r, err)
	}
	seen := gather(t, sub, "idle")
	kinds := types(seen)
	if kinds[0] != "user" || kinds[len(kinds)-2] != "turn_end" || !contains(kinds, "tool_start") {
		t.Fatalf("events: %v", kinds)
	}
	var text strings.Builder
	for i, ev := range seen {
		if i > 0 && ev.Seq() != seen[i-1].Seq()+1 {
			t.Fatalf("seq %d after %d", ev.Seq(), seen[i-1].Seq())
		}
		switch ev.Type() {
		case "tool_end":
			if ev["output"] != "hi" || ev["ok"] != true {
				t.Fatalf("tool_end: %v", ev)
			}
		case "text":
			text.WriteString(ev["delta"].(string))
		}
	}
	if text.String() != "Made **made.txt**." {
		t.Fatalf("text: %q", text.String())
	}
	if end := seen[len(seen)-2]; end["status"] != "replied" {
		t.Fatalf("turn_end: %v", end)
	}
	if st := seen[len(seen)-1]["state"].(Event); st["busy"] != false || st["title"] != "make a file" ||
		st["model_calls"] != int64(2) {
		t.Fatalf("state: %v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(project, "made.txt")); string(b) != "hi\n" {
		t.Fatalf("made.txt: %q", b)
	}
	first := string(e.Requests()[0])
	if !strings.Contains(first, "<context>") || !strings.Contains(first, "make a file") {
		t.Fatalf("first request: %s", first)
	}
	h := History(s.Dir)
	if got := types(h); strings.Join(got, ",") != "user,tool,assistant,changes" {
		t.Fatalf("history: %v", got)
	}
	if h[0]["text"] != "make a file" || h[1]["output"] != "hi" || h[2]["text"] != "Made **made.txt**." {
		t.Fatalf("history: %v", h)
	}
	msgs := session.Messages(s.Dir)
	if len(msgs) != 1 || msgs[0].Text != "make a file" || msgs[0].Items != 0 {
		t.Fatalf("messages.json: %+v", msgs)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestAStoppedTurnGivesBackWhatWasSentMeanwhile(t *testing.T) {
	e, project := setup(t, controltest.Step{Command: "echo begun; sleep 30"}, controltest.Step{Text: "never said"})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("wait a while", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	gather(t, sub, "tool_output")
	if r, err := s.Send("and then this", nil, "steer"); err != nil || r != "queued" {
		t.Fatalf("send while busy: %q %v", r, err)
	}
	if q := s.State()["queued"].([]string); len(q) != 1 || q[0] != "and then this" {
		t.Fatalf("queued: %v", q)
	}
	if err := s.Edit(func(*agent.Agent) error { return nil }); err == nil {
		t.Fatal("an edit ran while the model works")
	}
	t0 := time.Now()
	if err := s.Interrupt(); err != nil {
		t.Fatal(err)
	}
	seen := gather(t, sub, "idle")
	if time.Since(t0) > 10*time.Second {
		t.Fatalf("the stop took %v", time.Since(t0))
	}
	var end Event
	for _, ev := range seen {
		if ev.Type() == "turn_end" {
			end = ev
		}
	}
	if end == nil || end["status"] != "interrupted" || fmt.Sprint(end["not_sent"]) != "[and then this]" {
		t.Fatalf("turn_end: %v (%v)", end, types(seen))
	}
	if !contains(types(seen), "stopping") {
		t.Fatalf("no stopping event: %v", types(seen))
	}
	st := seen[len(seen)-1]["state"].(Event)
	if st["busy"] != false || len(st["queued"].([]string)) != 0 {
		t.Fatalf("state: %v", st)
	}
	if n := len(e.Requests()); n != 1 {
		t.Fatalf("%d requests", n)
	}
	if h := History(s.Dir); h[len(h)-1].Type() != "interrupt" {
		t.Fatalf("history: %v", types(h))
	}
}

func TestAQueuedMessageRunsAsTheNextTurn(t *testing.T) {
	hold := make(chan struct{})
	e, project := setup(t, controltest.Step{Text: "first", Hold: hold}, controltest.Step{Text: "second"})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("one", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Send("two", nil, "queue"); err != nil || r != "queued" {
		t.Fatalf("queue: %q %v", r, err)
	}
	if r, err := s.Send("three", nil, "bogus"); err == nil {
		t.Fatalf("a bad mode was taken: %q", r)
	}
	close(hold)
	seen := gather(t, sub, "idle")
	var users []string
	ends := 0
	for _, ev := range seen {
		switch ev.Type() {
		case "user":
			users = append(users, ev["text"].(string))
		case "turn_end":
			ends++
		}
	}
	if strings.Join(users, ",") != "one,two" || ends != 2 {
		t.Fatalf("events: %v users %v", types(seen), users)
	}
	if n := len(e.Requests()); n != 2 {
		t.Fatalf("%d requests", n)
	}
	if !strings.Contains(string(e.Requests()[1]), "two") {
		t.Fatal("the queued message did not reach the model")
	}
}

func TestAMessageTakenBackBeforeTheModelReadsIt(t *testing.T) {
	hold := make(chan struct{})
	_, project := setup(t, controltest.Step{Text: "first", Hold: hold})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("one", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send("later", nil, "queue"); err != nil {
		t.Fatal(err)
	}
	if err := s.Unqueue("", "nope"); err == nil {
		t.Fatal("an unknown id was taken back")
	}
	w := s.State()["queued_messages"].([]waiting)
	if err := s.Unqueue("", w[0].ID); err != nil {
		t.Fatal(err)
	}
	close(hold)
	seen := gather(t, sub, "idle")
	if !contains(types(seen), "unqueued") || strings.Count(strings.Join(types(seen), ","), "turn_end") != 1 {
		t.Fatalf("events: %v", types(seen))
	}
}

func TestNoCredentialsIsSaidBeforeATurn(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("FREEHAND_HOME", filepath.Join(tmp, "home"))
	t.Setenv("OPENAI_API_KEY", "")
	s := open(t, tmp)
	_, err := s.Send("hello", nil, "steer")
	if err == nil || !strings.Contains(err.Error(), "freehand login") {
		t.Fatalf("send: %v", err)
	}
	if s.Busy() || len(History(s.Dir)) != 0 {
		t.Fatal("a turn started")
	}
}

func TestClosingStopsARunningTurn(t *testing.T) {
	_, project := setup(t, controltest.Step{Command: "sleep 30"})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	if _, err := s.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	gather(t, sub, "tool_start")
	t0 := time.Now()
	s.Close()
	if time.Since(t0) > 10*time.Second {
		t.Fatalf("close took %v", time.Since(t0))
	}
	for range sub.C() {
	}
	if _, err := s.Send("again", nil, "steer"); err != ErrClosed {
		t.Fatalf("send after close: %v", err)
	}
}
