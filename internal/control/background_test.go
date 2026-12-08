package control

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control/controltest"
)

func TestTheFirstExchangeNamesTheSessionAndRunsThePostTurnHook(t *testing.T) {
	e, project := setup(t, controltest.Step{Text: "Fixed it."},
		controltest.Step{Text: "**Title: Fix the build.**\nmore"})
	if err := config.SaveSetting("session_titles", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSetting("hooks", map[string]any{"post_turn": "echo done > post_turn.txt"}); err != nil {
		t.Fatal(err)
	}
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("the build fails", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	seen := gather(t, sub, "title")
	if ev := seen[len(seen)-1]; ev["title"] != "Fix the build" || sessionTitle(s.Dir) != "Fix the build" {
		t.Fatalf("title: %v / %q", ev, sessionTitle(s.Dir))
	}
	reqs := e.Requests()
	if body := string(reqs[len(reqs)-1]); len(reqs) != 2 || !strings.Contains(body, "You name conversations") ||
		!strings.Contains(body, `The reply began:\nFixed it.`) || !strings.Contains(body, `"tools": []`) {
		t.Fatalf("title request: %d %s", len(reqs), body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, err := os.ReadFile(filepath.Join(project, "post_turn.txt")); err == nil && strings.Contains(string(b), "done") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("post_turn hook did not run")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTheNextMessageIsSuggestedOncePerTurn(t *testing.T) {
	e, project := setup(t, controltest.Step{Text: "Done."}, controltest.Step{Text: "\"Run the tests\""})
	if err := config.SaveSetting("next_question", true); err != nil {
		t.Fatal(err)
	}
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	if _, err := s.Send("add a test", nil, "steer"); err != nil {
		t.Fatal(err)
	}
	gather(t, sub, "idle")
	turn, _ := s.State()["suggestion_turn"].(string)
	if turn == "" {
		t.Fatalf("no suggestion turn: %v", s.State())
	}
	if got := s.Suggest("other", false); got["status"] != "stale" {
		t.Fatalf("stale: %v", got)
	}
	if got := s.Suggest(turn, false); got["status"] != "pending" {
		t.Fatalf("request: %v", got)
	}
	seen := gather(t, sub, "suggestion")
	if ev := seen[len(seen)-1]; ev["status"] != "ready" || ev["text"] != "Run the tests" || ev["turn"] != turn {
		t.Fatalf("suggestion: %v", ev)
	}
	if got := s.Suggest(turn, false); got["status"] != "ready" || len(e.Requests()) != 2 {
		t.Fatalf("second ask: %v (%d requests)", got, len(e.Requests()))
	}
	if !strings.Contains(string(e.Requests()[1]), "Predict the person") {
		t.Fatalf("suggestion request: %s", e.Requests()[1])
	}
	if got := s.Suggest(turn, true); got["status"] != "cancelled" {
		t.Fatalf("cancel: %v", got)
	}
}

func TestCleanTitle(t *testing.T) {
	for in, want := range map[string]string{
		"**Title: \"Fix the build\".**": "Fix the build\"",
		"**Title: Fix the build**":      "Fix the build",
		"\n\n# 标题：修复构建。\n":              "修复构建",
		"  'Plain'  ":                   "Plain",
		"":                              "",
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("cleanTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
