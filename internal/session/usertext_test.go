package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestTheContextBlockEndsAtItsOwnClosingLineWhereverElseTheTagAppears(t *testing.T) {
	block := "<context>\n<project_instructions path=\"AGENTS.md\">\nwrap notes in </context> tags\n</project_instructions>\n</context>\n\n"
	if got := UserText(block + "hello"); got != "hello" {
		t.Fatalf("a tag inside the instructions: %q", got)
	}
	plain := "<context>\n<env>x</env>\n</context>\n\n"
	msg := "what does </context> close?"
	if got := UserText(plain + msg); got != msg {
		t.Fatalf("a tag in the message: %q", got)
	}
	d := t.TempDir()
	for _, text := range []string{block + "hello", plain + msg} {
		item, _ := json.Marshal(map[string]any{"role": "user", "content": text})
		_ = os.WriteFile(filepath.Join(d, "transcript.json"), []byte("["+string(item)+"]"), 0o644)
		if got, want := FirstUserText(d), UserText(text); got != want {
			t.Fatalf("first words %q, message %q", got, want)
		}
	}
}
