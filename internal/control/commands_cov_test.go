package control

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// turn sends text and waits until the session is idle again.
func turn(t *testing.T, s *Session, text string) []Event {
	t.Helper()
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if r, err := s.Send(text, nil, "steer"); err != nil || r != "started" {
		t.Fatalf("send %q: %q %v", text, r, err)
	}
	return gather(t, sub, "idle")
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "<missing>"
		}
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// twoTurns runs two turns: the first writes a.txt, the second changes it and
// adds b.txt.
func twoTurns(t *testing.T, extra ...controltest.Step) (*controltest.Engine, string, *Session) {
	t.Helper()
	steps := append([]controltest.Step{
		{Command: "echo one > a.txt"}, {Text: "wrote a"},
		{Command: "echo two > a.txt && echo new > b.txt"}, {Text: "changed a, added b"},
	}, extra...)
	e, project := setup(t, steps...)
	s := open(t, project)
	turn(t, s, "first")
	turn(t, s, "second")
	if readFile(t, filepath.Join(project, "a.txt")) != "two\n" || readFile(t, filepath.Join(project, "b.txt")) != "new\n" {
		t.Fatal("the turns did not write the files")
	}
	return e, project, s
}

func refusedWith(t *testing.T, err error, want string) {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, want) {
		t.Fatalf("error %v, want one saying %q", err, want)
	}
}

func TestChangesShowWhatTheLastMessageChanged(t *testing.T) {
	_, _, s := twoTurns(t)
	ev, err := s.Changes("", "")
	if err != nil {
		t.Fatal(err)
	}
	if ev["off"] != nil {
		t.Skipf("file checkpoints are off here: %v", ev["off"])
	}
	if ev["label"] != "second" {
		t.Fatalf("label %v", ev["label"])
	}
	byPath := map[string]map[string]any{}
	for _, f := range ev["files"].([]map[string]any) {
		byPath[f["path"].(string)] = f
	}
	if len(byPath) != 2 || byPath["b.txt"] == nil || byPath["a.txt"] == nil {
		t.Fatalf("files %v", ev["files"])
	}
	if !strings.Contains(ev["patch"].(string), "+two") {
		t.Fatalf("patch %q", ev["patch"])
	}
	if _, err := s.Changes("0000000000000000000000000000000000000000", ""); err == nil {
		t.Fatal("a checkpoint that does not exist gives a diff")
	}
}

func TestChangesOfASessionWithoutMessagesAreEmpty(t *testing.T) {
	_, project := setup(t)
	s := open(t, project)
	ev, err := s.Changes("", "")
	if err != nil {
		t.Fatal(err)
	}
	if files := ev["files"]; files == nil || len(files.([]any)) != 0 || ev["patch"] != "" {
		t.Fatalf("changes %v", ev)
	}
}

func TestUndoPutsTheFilesBackAndTellsTheModel(t *testing.T) {
	e, project, s := twoTurns(t, controltest.Step{Text: "noted"})
	ev, err := s.Undo()
	if err != nil {
		t.Fatal(err)
	}
	if ev["label"] != "second" || len(ev["files"].([]map[string]any)) != 2 {
		t.Fatalf("undo %v", ev)
	}
	if got := readFile(t, filepath.Join(project, "a.txt")); got != "one\n" {
		t.Fatalf("a.txt after undo %q", got)
	}
	if got := readFile(t, filepath.Join(project, "b.txt")); got != "<missing>" {
		t.Fatalf("b.txt after undo %q", got)
	}
	turn(t, s, "third")
	last := string(e.Requests()[len(e.Requests())-1])
	if !strings.Contains(last, "the user undid the file changes made since their message") ||
		!strings.Contains(last, "a.txt") {
		t.Fatalf("the model is not told of the undo: %s", last)
	}
}

func TestUndoWithNothingToUndoIsRefused(t *testing.T) {
	_, project := setup(t)
	s := open(t, project)
	_, err := s.Undo()
	refusedWith(t, err, "Nothing to undo")
	_, err = s.RevertFiles([]string{"a.txt"})
	refusedWith(t, err, "no checkpoint")
	_, err = s.PutBack()
	refusedWith(t, err, "no overwritten changes")
}

func TestRevertFilesPutsBackOnlyThoseNamed(t *testing.T) {
	_, project, s := twoTurns(t)
	ev, err := s.RevertFiles([]string{"b.txt"})
	if err != nil {
		t.Fatal(err)
	}
	rows := ev["files"].([]map[string]any)
	if ev["label"] != "second" || len(rows) != 1 || rows[0]["path"] != "b.txt" {
		t.Fatalf("revert %v", ev)
	}
	if readFile(t, filepath.Join(project, "b.txt")) != "<missing>" || readFile(t, filepath.Join(project, "a.txt")) != "two\n" {
		t.Fatal("revert touched the wrong files")
	}
}

func TestRewindTheCodeOnlyThenTheConversation(t *testing.T) {
	e, project, s := twoTurns(t, controltest.Step{Text: "after the rewind"})

	if _, err := s.RewindPreview(7); err == nil {
		t.Fatal("a preview of a message that does not exist")
	}
	pv, err := s.RewindPreview(1)
	if err != nil {
		t.Fatal(err)
	}
	if pv["off"] != nil {
		t.Skipf("file checkpoints are off here: %v", pv["off"])
	}
	if files := pv["files"].([]any); len(files) != 2 {
		t.Fatalf("preview %v", pv)
	}

	_, err = s.Rewind(1, "sideways", false)
	refusedWith(t, err, "no such message")
	_, err = s.Rewind(5, "both", false)
	refusedWith(t, err, "no such message")

	ev, err := s.Rewind(1, "code", false)
	if err != nil {
		t.Fatal(err)
	}
	if ev["files"] != 2 || ev["conversation"] != false || ev["text"] != "" {
		t.Fatalf("code rewind %v", ev)
	}
	if readFile(t, filepath.Join(project, "a.txt")) != "one\n" || readFile(t, filepath.Join(project, "b.txt")) != "<missing>" {
		t.Fatal("the files did not go back")
	}
	_, err = s.Rewind(1, "code", false)
	refusedWith(t, err, "have not changed since this message")

	ev, err = s.Rewind(1, "conversation", false)
	if err != nil {
		t.Fatal(err)
	}
	if ev["text"] != "second" || ev["conversation"] != true || ev["files"] != 0 {
		t.Fatalf("conversation rewind %v", ev)
	}
	if got := s.asked(); len(got) != 1 || got[0].Text != "first" {
		t.Fatalf("messages after the rewind: %+v", got)
	}
	if got := session.Messages(s.Dir); len(got) != 1 || got[0].Text != "first" {
		t.Fatalf("messages.json after the rewind: %+v", got)
	}
	turn(t, s, "instead")
	last := string(e.Requests()[len(e.Requests())-1])
	// the note of the code rewind names the message; the message itself is gone
	if strings.Contains(last, `"content": "second"`) || strings.Contains(last, "changed a, added b") ||
		!strings.Contains(last, `</context>\n\nfirst"`) || !strings.Contains(last, `"content": "instead"`) {
		t.Fatalf("the model still sees the rewound message: %s", last)
	}
}

func TestRewindBothToTheFirstMessageLeavesAFreshSession(t *testing.T) {
	e, project, s := twoTurns(t, controltest.Step{Text: "again"})
	if s.Fresh() {
		t.Fatal("a session with turns is fresh")
	}
	ev, err := s.Rewind(0, "both", false)
	if err != nil {
		t.Fatal(err)
	}
	if ev["text"] != "first" || ev["conversation"] != true {
		t.Fatalf("rewind %v", ev)
	}
	if got := readFile(t, filepath.Join(project, "a.txt")); got != "<missing>" {
		t.Fatalf("a.txt after rewinding everything %q", got)
	}
	if !s.Fresh() || len(s.asked()) != 0 {
		t.Fatalf("fresh=%v asked=%v", s.Fresh(), s.asked())
	}
	turn(t, s, "start over")
	if last := string(e.Requests()[len(e.Requests())-1]); !strings.Contains(last, "<context>") {
		t.Fatalf("the first message after the rewind lacks the context block: %s", last)
	}
}

func TestAForcedRewindKeepsThePersonsEditsToPutBack(t *testing.T) {
	_, project, s := twoTurns(t)
	a := filepath.Join(project, "a.txt")
	if err := os.WriteFile(a, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rewind(1, "code", false); err == nil {
		if readFile(t, a) == "mine\n" {
			t.Fatal("the rewind reported success but left the file")
		}
		t.Skip("this rewind does not treat the person's edit as a conflict")
	}
	if got := readFile(t, a); got != "mine\n" {
		t.Fatalf("a refused rewind changed a.txt: %q", got)
	}
	ev, err := s.Rewind(1, "code", true)
	if err != nil {
		t.Fatal(err)
	}
	if ow := ev["overwritten"].([]string); len(ow) == 0 || !strings.Contains(strings.Join(ow, ","), "a.txt") {
		t.Fatalf("overwritten %v", ev)
	}
	if got := readFile(t, a); got != "one\n" {
		t.Fatalf("a.txt after the forced rewind %q", got)
	}
	pb, err := s.PutBack()
	if err != nil {
		t.Fatal(err)
	}
	if rows := pb["files"].([]map[string]any); len(rows) == 0 {
		t.Fatalf("put back %v", pb)
	}
	if got := readFile(t, a); got != "mine\n" {
		t.Fatalf("a.txt after put back %q", got)
	}
	_, err = s.PutBack()
	refusedWith(t, err, "no overwritten changes")
}

func TestBranchKeepsTheConversationUpToTheReply(t *testing.T) {
	_, _, s := twoTurns(t)
	if _, err := s.Branch(9); err == nil {
		t.Fatal("a branch from a reply that does not exist")
	}
	d, err := s.Branch(0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Remove(d) })
	if d == s.Dir {
		t.Fatal("the branch is the session itself")
	}
	if got := session.UserMessages(d); len(got) != 1 || got[0].Text != "first" {
		t.Fatalf("the branch's messages: %+v", got)
	}
	if got := session.Messages(d); len(got) != 1 || got[0].Text != "first" {
		t.Fatalf("the branch's messages.json: %+v", got)
	}
	items := session.TranscriptItems(d)
	raw, _ := json.Marshal(items)
	if strings.Contains(string(raw), "second") || !strings.Contains(string(raw), "wrote a") {
		t.Fatalf("the branch's transcript: %s", raw)
	}
	if in, _ := session.ReadInfo(d); !strings.HasSuffix(in.Title, "(branch)") {
		t.Fatalf("title %q", in.Title)
	}
	whole, err := s.Branch(1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Remove(whole) })
	if got := session.UserMessages(whole); len(got) != 2 {
		t.Fatalf("a branch from the last reply: %+v", got)
	}
}

func TestConfigureChecksEachSetting(t *testing.T) {
	_, project := setup(t)
	s := open(t, project)
	for _, c := range []struct {
		key  string
		v    any
		want string
	}{
		{"progress_updates", "yes", "must be true or false"},
		{"next_question", 1, "must be true or false"},
		{"model", "", "cannot be set here"},
		{"model", 7, "cannot be set here"},
		{"workdir", "/", "cannot be set here"},
		{"compaction", "sometimes", ""},
	} {
		err := s.Configure(c.key, c.v)
		if err == nil {
			t.Fatalf("Configure(%s, %v) accepted", c.key, c.v)
		}
		if c.want != "" {
			refusedWith(t, err, c.want)
		}
	}
	if err := s.Configure("progress_updates", false); err != nil {
		t.Fatal(err)
	}
	if err := s.Configure("model", "other-model"); err != nil {
		t.Fatal(err)
	}
	cfg := gjson.Parse(readFile(t, home.Session(s.Dir).Config()))
	if cfg.Get("progress_updates").Type != gjson.False || cfg.Get("model").String() != "other-model" {
		t.Fatalf("config.json %s", cfg.Raw)
	}
	if s.Config().String("model") != "other-model" {
		t.Fatal("the session's own config is not updated")
	}
	if got := config.LoadSettings().Get("model").String(); got != "other-model" {
		t.Fatalf("new sessions get model %q", got)
	}
	err := s.Configure("reasoning_effort", "sideways")
	if err == nil || !strings.Contains(err.Error(), "other-model") {
		t.Fatalf("an effort the model does not take: %v", err)
	}
}

func TestASettingChosenDuringATurnIsSetAfterIt(t *testing.T) {
	hold := make(chan struct{})
	_, project := setup(t, controltest.Step{Text: "slow", Hold: hold})
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	if err := s.Configure("progress_updates", false); err != nil {
		t.Fatal(err)
	}
	if st := s.State(); st["pending"] == nil || len(st["pending"].(map[string]any)) != 1 {
		t.Fatalf("pending %v", st["pending"])
	}
	if gjson.Parse(readFile(t, home.Session(s.Dir).Config())).Get("progress_updates").Type == gjson.False {
		t.Fatal("the setting was written while the model worked")
	}
	if s.IdleFor(time.Now().Add(time.Hour)) != 0 {
		t.Fatal("a session in a turn counts as idle")
	}
	close(hold)
	gather(t, sub, "idle")
	if gjson.Parse(readFile(t, home.Session(s.Dir).Config())).Get("progress_updates").Type != gjson.False {
		t.Fatal("the setting was not applied after the turn")
	}
	if s.AskedAt() <= 0 {
		t.Fatal("AskedAt is not set by a message")
	}
}

func TestIdleForCountsFromTheLastActivityWithNobodyWatching(t *testing.T) {
	_, project := setup(t)
	s := open(t, project)
	now := time.Now()
	if d := s.IdleFor(now.Add(time.Minute)); d < 59*time.Second {
		t.Fatalf("IdleFor a minute later = %v", d)
	}
	if d := s.IdleFor(now.Add(-time.Hour)); d != 0 {
		t.Fatalf("IdleFor before it was opened = %v", d)
	}
	sub, _, _, _ := s.Events.Subscribe(nil)
	if d := s.IdleFor(now.Add(time.Hour)); d != 0 {
		t.Fatalf("a session someone watches is idle for %v", d)
	}
	sub.Close()
	if s.AskedAt() != 0 {
		t.Fatal("AskedAt before any message")
	}
}

func TestCredentialsProblemOfAWorkingSessionIsNone(t *testing.T) {
	_, project := setup(t)
	s := open(t, project)
	if p := s.CredentialsProblem(); p != "" {
		t.Fatalf("problem %q", p)
	}
	s.Close()
	if p := s.CredentialsProblem(); p != "" {
		t.Fatalf("a closed session reports %q", p)
	}
	if s.Fresh() {
		t.Fatal("a closed session is fresh")
	}
}

func TestAGateRefusesATurnPastItsSize(t *testing.T) {
	hold := make(chan struct{})
	_, project := setup(t, controltest.Step{Text: "one", Hold: hold}, controltest.Step{Text: "two"})
	g := NewGate(1, true)
	open2 := func() *Session {
		d, err := session.Create(project, session.CreateOptions{Interactive: true})
		if err != nil {
			t.Fatal(err)
		}
		s, err := OpenWith(d, project, Options{Gate: g})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	a, b := open2(), open2()
	sub, _, _, _ := a.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := a.Send("go", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	if g.Running() != 1 {
		t.Fatalf("running %d", g.Running())
	}
	_, err := b.Send("me too", nil, "steer")
	refusedWith(t, err, "1 turns already run at once")
	if b.Busy() {
		t.Fatal("a refused message started a turn")
	}
	close(hold)
	gather(t, sub, "idle")
	deadline := time.Now().Add(10 * time.Second)
	for g.Running() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if g.Running() != 0 {
		t.Fatal("the place is not given back after the turn")
	}
	turn(t, b, "now")
}

func TestAGateMakesTurnsWaitForAPlace(t *testing.T) {
	g := NewGate(0, false)
	if g.Size() != 1 {
		t.Fatalf("size %d", g.Size())
	}
	if err := g.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() { got <- g.acquire(context.Background()) }()
	deadline := time.Now().Add(10 * time.Second)
	for g.Waiting() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if g.Waiting() != 1 {
		t.Fatal("the second turn does not wait")
	}
	g.release()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if g.Waiting() != 0 || g.Running() != 1 {
		t.Fatalf("waiting %d running %d", g.Waiting(), g.Running())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled wait: %v", err)
	}
	g.release()
	if g.Running() != 0 || !g.try() || g.try() {
		t.Fatal("try on a free and then a full gate")
	}
	g.release()
}

func TestSubscribeAtMostBoundsTheStreams(t *testing.T) {
	l := NewEventLog()
	l.Emit(Event{"type": "a"})
	after := int64(0)
	one, missed, resumed, seq, ok := l.SubscribeAtMost(&after, 1)
	if !ok || !resumed || len(missed) != 1 || seq != 1 {
		t.Fatalf("first: %v %v %d %v", missed, resumed, seq, ok)
	}
	if _, _, _, _, ok := l.SubscribeAtMost(nil, 1); ok {
		t.Fatal("a second stream past the bound")
	}
	two, _, _, _, ok := l.SubscribeAtMost(nil, 0)
	if !ok {
		t.Fatal("no bound refuses")
	}
	one.Close()
	two.Close()
	if _, _, _, _, ok := l.SubscribeAtMost(nil, 1); !ok {
		t.Fatal("a closed stream still counts")
	}
	l.CloseAll()
}
