package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

func journal(t *testing.T, d string, lines ...string) {
	t.Helper()
	write(t, filepath.Join(d, "log", "journal.jsonl"), strings.Join(lines, "\n")+"\n")
}

func TestExportMarkdownWritesEveryKindOfRecord(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "session.json"), `{"id":"s1","cwd":"/work","created":"2026-01-02T03:04:05+0000","title":"Fix it"}`)
	write(t, filepath.Join(d, "config.json"), `{"provider":"anthropic","model":"claude-x"}`)
	out1 := filepath.Join(d, "out1.txt")
	write(t, out1, "header line\nhello\nworld\n")
	long := filepath.Join(d, "long.txt")
	var b strings.Builder
	b.WriteString("header\n")
	for i := 0; i < 10; i++ {
		b.WriteString("line" + string(rune('0'+i)) + "\n")
	}
	write(t, long, b.String())
	empty := filepath.Join(d, "empty.txt")
	write(t, empty, "only a header\n\n")
	esc := func(p string) string { return strings.ReplaceAll(p, `\`, `\\`) }
	journal(t, d,
		`{"kind":"user","text":"<context>\nenv\n</context>\n\nplease fix"}`,
		`{"kind":"user","text":"also this","queued":true}`,
		`{"kind":"user","text":"shared file text","context_only":true}`,
		`not json at all`,
		`["an","array"]`,
		`{"kind":"assistant","text":""}`,
		`{"kind":"assistant","text":"Looking."}`,
		`{"kind":"tool_call","tool":"bash","args":"{\"command\":\"ls -la\"}"}`,
		`{"kind":"tool_result","tool":"bash","output":"`+esc(out1)+`","exit_code":0,"duration_s":1.5}`,
		`{"kind":"tool_result","tool":"bash","output":"`+esc(long)+`","exit_code":2,"duration_s":0.1,"killed":true}`,
		`{"kind":"tool_call","tool":"bash","args":"{\"command\":"}`,
		`{"kind":"tool_call","tool":"apply_patch","args":"{\"patch\":\"  --- a\\n+++ b  \"}"}`,
		`{"kind":"tool_call","tool":"bash","args":"{\"command\":\"true\"}"}`,
		`{"kind":"tool_result","tool":"bash","output":"`+esc(empty)+`","exit_code":0,"duration_s":0}`,
		`{"kind":"tool_call","tool":"bash","args":"{\"command\":\"sleep 1\"}"}`,
		`{"kind":"transcript_edit","viewed":["a.png","b.png"]}`,
		`{"kind":"transcript_edit","when":"between turns","items_before":10,"items_after":4}`,
		`{"kind":"transcript_edit","items_before":4,"items_after":3}`,
		`{"kind":"tool_call","tool":"view","args":"{\"path\":\"x\"}"}`,
		`{"kind":"interrupt"}`,
		`{"kind":"tool_call","tool":"finish","args":"{\"summary\":\"done\"}"}`,
		`{"kind":"tool_call","tool":"bash","args":"{\"command\":\"echo open\"}"}`,
	)
	write(t, home.Session(d).Meta(), `{"model_calls":3,"tool_calls":7,"input_tokens":1234567,"cached_tokens":617283,"output_tokens":4321,"cost_usd":0.125,"turn":2}`)

	md := ExportMarkdown(d, 4)
	for _, want := range []string{
		"# Fix it\n\nFreehand session `" + filepath.Base(d) + "` · /work · anthropic claude-x · started 2026-01-02T03:04:05+0000\n",
		"## You\n\nplease fix\n",
		"## You (queued while the model worked)\n\nalso this\n",
		"## You (shared)\n\n````text\nshared file text\n````\n",
		"## Model\n\nLooking.\n",
		"````console\n$ ls -la\nhello\nworld\n[exit 0, 1.5s]\n````\n",
		"line0\nline1\n… 6 lines …\nline8\nline9\n[killed (timeout), 0.1s]\n````\n",
		"$ \n````\n", // arguments cut off: the command is unknown, the block still closes
		"````diff\n--- a\n+++ b\n````\n",
		"$ true\n[exit 0, 0s]\n````\n",
		"$ sleep 1\n````\n",
		"> ◉ The model viewed 2 image(s)\n",
		"> ↺ You edited the context: 10 → 4 items\n",
		"> ↺ The model edited the context: 4 → 3 items\n",
		"`view` {\"path\":\"x\"}\n",
		"> ⏹ interrupted\n",
		"**Finished:** done\n",
		"$ echo open\n````\n",
		"---\n\n3 model calls · 7 tool calls · input 1,234,567 tokens (50% cached) · output 4,321 · $0.12 at API prices\n",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("export lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "header line") || strings.Contains(md, "an\",\"array") || strings.Contains(md, "<context>") {
		t.Fatalf("export shows what it should not:\n%s", md)
	}
	if strings.Count(md, "````")%2 != 0 {
		t.Fatalf("a fence is left open:\n%s", md)
	}
}

func TestExportMarkdownOfABareSessionUsesItsDefaults(t *testing.T) {
	d := t.TempDir()
	write(t, home.Session(d).Meta(), `{"input_tokens":0,"cost_known":false}`)
	write(t, filepath.Join(d, "config.json"), `{"model":null}`)
	write(t, filepath.Join(d, "session.json"), `{}`)
	md := ExportMarkdown(d, 0)
	if !strings.HasPrefix(md, "# "+filepath.Base(d)+"\n") {
		t.Fatalf("title:\n%s", md)
	}
	if !strings.Contains(md, "openai-responses None") {
		t.Fatalf("provider and model defaults:\n%s", md)
	}
	if !strings.Contains(md, "(0% cached)") || !strings.Contains(md, "cost unknown") {
		t.Fatalf("usage line:\n%s", md)
	}

	none := t.TempDir()
	md = ExportMarkdown(none, 10)
	if strings.Contains(md, "---") || strings.Count(md, "\n") > 4 {
		t.Fatalf("a folder with nothing in it:\n%s", md)
	}
}

func TestGroupThousands(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", -1234567: "-1,234,567", 100000: "100,000"} {
		if got := groupThousands(n); got != want {
			t.Errorf("groupThousands(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestToolArgsKeepsTextThatIsNotAnObject(t *testing.T) {
	if a := toolArgs(`{"command":"ls"}`); a["command"] != "ls" {
		t.Fatalf("%v", a)
	}
	for _, raw := range []string{`{"command":`, `null`, `[1]`, ``} {
		if a := toolArgs(raw); a["_truncated"] != raw || len(a) != 1 {
			t.Fatalf("toolArgs(%q) = %v", raw, a)
		}
	}
}

func TestUserMessagesFollowRewindsAndSkipBadLines(t *testing.T) {
	d := t.TempDir()
	journal(t, d,
		`{"kind":"user","text":"one","ts":1}`,
		`{"kind":"user","text":"queued","queued":true,"ts":2}`,
		`garbage`,
		`{"kind":"user","text":"two","ts":3}`,
		`{"kind":"user","text":"ctx","context_only":true}`,
		`{"kind":"rewind","users":1}`,
		`{"kind":"user","text":"three","ts":4}`,
		`{"kind":"rewind","users":5}`,
	)
	got := UserMessages(d)
	var texts []string
	for _, m := range got {
		texts = append(texts, m.Text)
	}
	if strings.Join(texts, ",") != "one,queued,three" {
		t.Fatalf("UserMessages = %v", got)
	}
	if !got[1].Queued || got[2].TS != 4 {
		t.Fatalf("fields: %+v", got)
	}
	if UserMessages(t.TempDir()) != nil {
		t.Fatal("a session without a journal has messages")
	}
}

func TestItemTextAndFirstUserText(t *testing.T) {
	it := gjson.Parse(`{"content":[{"text":"a"},{"type":"image"},{"text":"b"}]}`)
	if got := ItemText(it); got != "ab" {
		t.Fatalf("ItemText parts = %q", got)
	}
	if got := ItemText(gjson.Parse(`{"content":"plain"}`)); got != "plain" {
		t.Fatalf("ItemText string = %q", got)
	}
	if got := ItemText(gjson.Parse(`{"content":7}`)); got != "" {
		t.Fatalf("ItemText number = %q", got)
	}

	d := t.TempDir()
	write(t, filepath.Join(d, "transcript.json"), `{"items":[1,{"role":"assistant","content":"x"},
		{"role":"user","content":[{"text":"<context>\nc\n</context>\n\nfirst line\r\nsecond"}]}]}`)
	if got := FirstUserText(d); got != "first line" {
		t.Fatalf("FirstUserText = %q", got)
	}
	write(t, filepath.Join(d, "transcript.json"), `[{"role":"user","content":"<context>only context"}]`)
	if got := FirstUserText(d); got != "" {
		t.Fatalf("a first message that is only context = %q", got)
	}
	write(t, filepath.Join(d, "transcript.json"), `"not a list"`)
	if TranscriptItems(d) != nil {
		t.Fatal("a transcript that is not a list has items")
	}
}

func TestClipCountsCharactersNotBytes(t *testing.T) {
	if got := Clip("héllo", 2); got != "hé" {
		t.Fatalf("Clip = %q", got)
	}
	if got := Clip("ab", 5); got != "ab" {
		t.Fatalf("Clip short = %q", got)
	}
	if got := Clip("ab", 0); got != "" {
		t.Fatalf("Clip 0 = %q", got)
	}
}

func TestReadInfoFallsBackWhereSessionJSONIsSilent(t *testing.T) {
	d := t.TempDir()
	if _, ok := ReadInfo(d); ok {
		t.Fatal("no session.json is a session")
	}
	write(t, filepath.Join(d, "session.json"), `[1,2]`)
	if _, ok := ReadInfo(d); ok {
		t.Fatal("a list is a session")
	}
	write(t, filepath.Join(d, "session.json"), `{"cwd":"/w"}`)
	write(t, filepath.Join(d, "messages.json"), `[{"items":0,"commit":null,"text":"hi","time":1700000000.5}]`)
	in, ok := ReadInfo(d)
	if !ok || in.ID != filepath.Base(d) || in.Project != "/w" || !in.HasMessages || in.Named {
		t.Fatalf("ReadInfo = %+v", in)
	}
	if in.Asked.Unix() != 1700000000 || in.Asked.Nanosecond() != 500000000 {
		t.Fatalf("Asked = %v", in.Asked)
	}
	write(t, filepath.Join(d, "session.json"), `{"cwd":"/w","project":null}`)
	if in, _ := ReadInfo(d); in.Project != "" {
		t.Fatalf("a session outside a project: %q", in.Project)
	}
}

func TestPyFloatAlwaysHasAFraction(t *testing.T) {
	for f, want := range map[float64]string{1: "1.0", 1.25: "1.25", 0: "0.0", -3: "-3.0"} {
		if got := PyFloat(f); got != want {
			t.Errorf("PyFloat(%v) = %q, want %q", f, got, want)
		}
	}
	if n := Now(); n < 1.7e9 {
		t.Fatalf("Now = %v", n)
	}
}

func TestMessagesOfABrokenFileAreNone(t *testing.T) {
	d := t.TempDir()
	if Messages(d) != nil {
		t.Fatal("no file")
	}
	write(t, filepath.Join(d, "messages.json"), `{"not":"a list"}`)
	if got := Messages(d); len(got) != 0 {
		t.Fatalf("Messages = %v", got)
	}
	if err := os.WriteFile(filepath.Join(d, "messages.json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Messages(d); len(got) != 0 {
		t.Fatalf("Messages of an empty file = %v", got)
	}
}
