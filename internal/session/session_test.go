package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

func TestCreateListFindForkRemove(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	cwd := t.TempDir()
	d, err := Create(cwd, CreateOptions{Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(d, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(cfg, "model").String() == "" || gjson.GetBytes(cfg, "workdir").String() != cwd {
		t.Fatalf("config %s", cfg)
	}
	if len(ForCwd(cwd, true)) != 0 {
		t.Fatal("an unused session is listed")
	}
	if err := SaveMessages(d, []Message{{Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if got := ForCwd(cwd, true); len(got) != 1 || got[0].Path != d {
		t.Fatalf("ForCwd %v", got)
	}
	id := filepath.Base(d)
	if Find(id[:len(id)-2]) != d {
		t.Fatal("Find by prefix")
	}
	if err := SetTitle(d, "my title"); err != nil {
		t.Fatal(err)
	}
	if info, ok := ReadInfo(d); !ok || info.Title != "my title" {
		t.Fatalf("title %+v", info)
	}
	f, err := Fork(d, nil, nil, -1)
	if err != nil || f == d {
		t.Fatalf("fork %v %v", f, err)
	}
	if len(All()) != 2 {
		t.Fatalf("All %d", len(All()))
	}
	if err := Remove(f); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatal("fork not removed")
	}
}

func TestMessagesRoundTrip(t *testing.T) {
	d := t.TempDir()
	c := "abc"
	in := []Message{{Items: 3, Commit: &c, Text: "hi", Time: 1.5}, {Items: 7, Text: "two"}}
	if err := SaveMessages(d, in); err != nil {
		t.Fatal(err)
	}
	out := Messages(d)
	if len(out) != 2 || *out[0].Commit != "abc" || out[1].Commit != nil || out[1].Items != 7 {
		t.Fatalf("%+v", out)
	}
}

func TestClipTitleAndUserText(t *testing.T) {
	if got := ClipTitle(strings.Repeat("word ", 40), 20); len([]rune(got)) > 20 {
		t.Fatalf("ClipTitle %q", got)
	}
	if got := UserText("<context>\nx\n</context>\n\nhello"); got != "hello" {
		t.Fatalf("UserText %q", got)
	}
}
