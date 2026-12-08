package server

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
)

// waitCount waits for n events of type kind.
func (st *stream) waitCount(t *testing.T, kind string, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		seen := st.events()
		k := 0
		for _, ev := range seen {
			if ev["type"] == kind {
				k++
			}
		}
		if k >= n {
			return seen
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fewer than %d %s events: %v", n, kind, kinds(st.events()))
	return nil
}

func paths(list any) []string {
	var out []string
	for _, x := range list.([]any) {
		out = append(out, x.(map[string]any)["path"].(string))
	}
	return out
}

func TestWhatATurnChangedIsShownUndoneAndRewound(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	e := engine(t, controltest.Step{Command: "echo one > a.txt"}, controltest.Step{Text: "First."},
		controltest.Step{Command: "echo two > b.txt"}, controltest.Step{Text: "Second."})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	at := "/api/sessions/" + sid
	ev := c.events(sid, "")
	c.request(at+"/message", map[string]any{"text": "first"})
	seen := ev.waitCount(t, "idle", 1)
	var changes map[string]any
	for _, x := range seen {
		if x["type"] == "changes" {
			changes = x
		}
	}
	if changes == nil || strings.Join(paths(changes["files"]), ",") != "a.txt" {
		t.Fatalf("changes event: %v", changes)
	}
	st, diff := c.request(at+"/changes?commit="+changes["commit"].(string)+"&to="+changes["to"].(string), nil)
	if st != 200 || !strings.Contains(diff["patch"].(string), "+one") {
		t.Fatalf("changes: %d %v", st, diff)
	}
	if st, _ := c.request(at+"/changes?commit=HEAD;rm", nil); st != 400 {
		t.Fatalf("a bad checkpoint: %d", st)
	}

	st, ran := c.request(at+"/shell", map[string]any{"command": "echo mine"})
	if st != 200 || ran["rc"] != 0.0 || ran["output"] != "mine" || ran["shared"] != true {
		t.Fatalf("shell: %d %v", st, ran)
	}
	c.request(at+"/message", map[string]any{"text": "second"})
	ev.waitCount(t, "idle", 2)
	told := strings.ReplaceAll(string(e.Requests()[2]), `\n`, "\n")
	if !strings.Contains(told, "I ran this command myself:\n$ echo mine\nmine") {
		t.Fatalf("the shell output was not shared: %.400s", told)
	}

	_, since := c.request(at+"/changes", nil)
	if since["label"] != "second" || strings.Join(paths(since["files"]), ",") != "b.txt" {
		t.Fatalf("since the last message: %v", since)
	}
	st, undone := c.request(at+"/undo", map[string]any{})
	files, _ := undone["files"].([]any)
	if st != 200 || len(files) != 1 || files[0].(map[string]any)["path"] != "b.txt" ||
		files[0].(map[string]any)["status"] != "A" {
		t.Fatalf("undo: %d %v", st, undone)
	}
	if _, err := os.Stat(filepath.Join(c.cwd, "b.txt")); err == nil {
		t.Fatal("b.txt is still there")
	}
	if st, _ := c.request(at+"/rewind", map[string]any{"n": 5, "what": "both"}); st != 409 {
		t.Fatalf("rewind to no message: %d", st)
	}
	st, back := c.request(at+"/rewind", map[string]any{"n": 1, "what": "conversation"})
	if st != 200 || back["text"] != "second" || back["conversation"] != true {
		t.Fatalf("rewind: %d %v", st, back)
	}
	var users []string
	for _, h := range back["history"].([]any) {
		if h.(map[string]any)["type"] == "user" {
			users = append(users, h.(map[string]any)["text"].(string))
		}
	}
	if strings.Join(users, ",") != "first" {
		t.Fatalf("history after rewind: %v", users)
	}
	st, back = c.request(at+"/rewind", map[string]any{"n": 0, "what": "code"})
	if st != 200 || back["files"] != 1.0 || back["text"] != "" {
		t.Fatalf("rewind code: %d %v", st, back)
	}
	if _, err := os.Stat(filepath.Join(c.cwd, "a.txt")); err == nil {
		t.Fatal("a.txt is still there")
	}
	_, ctx := c.request(at+"/context", nil)
	items := ctx["items"].([]any)
	if !strings.HasSuffix(ctx["path"].(string), "transcript.json") || items[0].(map[string]any)["kind"] != "user" {
		t.Fatalf("context: %v", ctx)
	}
	kindsSeen := map[string]bool{}
	for _, it := range items {
		m := it.(map[string]any)
		kindsSeen[m["kind"].(string)] = true
		if m["tokens"].(float64) <= 0 {
			t.Fatalf("an item without tokens: %v", m)
		}
	}
	for _, k := range []string{"user", "call", "result", "assistant"} {
		if !kindsSeen[k] {
			t.Fatalf("context kinds %v lack %s", kindsSeen, k)
		}
	}
}

func TestSettingsAreChangedFromThePageAndASavedKeyIsNeverSentBack(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	st, shown := c.request("/api/settings", nil)
	var primary []string
	ids := map[string]bool{}
	for _, x := range shown["credentials"].([]any) {
		m := x.(map[string]any)
		ids[m["id"].(string)] = true
		if m["primary"] == true {
			primary = append(primary, m["id"].(string))
		}
		if m["present"] == true {
			t.Fatalf("present credential: %v", m)
		}
	}
	if st != 200 || strings.Join(primary, ",") != "chatgpt,copilot,openai,anthropic" ||
		!ids["deepseek"] || !ids["openrouter"] || !ids["gemini"] {
		t.Fatalf("settings: %d %v", st, primary)
	}
	if _, state := c.request("/api/state", nil); state["ready"] != false {
		t.Fatal("ready without a credential")
	}
	_, shown = c.request("/api/settings", map[string]any{"key": "web_theme", "value": "dark"})
	if shown["values"].(map[string]any)["web_theme"] != "dark" || config.LoadSettings().String("web_theme") != "dark" {
		t.Fatalf("theme: %v", shown["values"])
	}
	_, shown = c.request("/api/settings", map[string]any{"key": "web_theme", "value": nil})
	if shown["values"].(map[string]any)["web_theme"] != nil || config.LoadSettings().Has("web_theme") {
		t.Fatal("theme not reset")
	}
	c.request("/api/settings", map[string]any{"key": "show_thinking", "value": "off"})
	if _, state := c.request("/api/state", nil); state["show_thinking"] != "off" {
		t.Fatal("show_thinking")
	}
	for _, kv := range [][2]any{{"sandbox", "danger-full-access"}, {"model", "x"}, {"api_base", "http://e.example"}} {
		if st, _ := c.request("/api/settings", map[string]any{"key": kv[0], "value": kv[1]}); st != 400 {
			t.Fatalf("%v: %d", kv[0], st)
		}
	}
	st, shown = c.request("/api/login", map[string]any{"service": "openai", "key": "  a-key-typed-into-the-page "})
	raw, _ := json.Marshal(shown)
	saved := map[string]any{}
	for _, x := range shown["credentials"].([]any) {
		if x.(map[string]any)["id"] == "openai" {
			saved = x.(map[string]any)
		}
	}
	if st != 200 || saved["present"] != true || saved["source"] != "saved" ||
		strings.Contains(string(raw), "a-key-typed-into-the-page") {
		t.Fatalf("login: %d %v", st, saved)
	}
	if _, state := c.request("/api/state", nil); state["ready"] != true {
		t.Fatal("not ready with a saved key")
	}
	if st, _ := c.request("/api/login", map[string]any{"service": "openai", "key": ""}); st != 400 {
		t.Fatal("an empty key")
	}
	_, shown = c.request("/api/logout", map[string]any{"service": "openai"})
	for _, x := range shown["credentials"].([]any) {
		if x.(map[string]any)["id"] == "openai" && x.(map[string]any)["present"] == true {
			t.Fatal("still present after logout")
		}
	}
	if st, _ := c.request("/api/logout", map[string]any{"service": "elsewhere"}); st != 400 {
		t.Fatal("logout of nothing")
	}
}

func TestThePageIsToldWhichServiceNewSessionsUse(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	if _, s := c.request("/api/settings", nil); s["current"] != "openai" {
		t.Fatalf("current: %v", s["current"])
	}
	store := auth.NewStore()
	if _, err := store.SetAPIKey("DEEPSEEK_API_KEY", "sk-deepseek"); err != nil {
		t.Fatal(err)
	}
	if _, s := c.request("/api/provider", map[string]any{"service": "deepseek"}); s["current"] != "deepseek" {
		t.Fatalf("deepseek: %v", s["current"])
	}
	if config.LoadSettings().String("model") != "deepseek-v4-pro" {
		t.Fatal("the preset's model was not set")
	}
	if _, s := c.request("/api/provider", map[string]any{"service": "openai"}); s["current"] != "openai" {
		t.Fatalf("openai: %v", s["current"])
	}
	_ = config.SaveSetting("api_base", "http://localhost:9999/v1")
	if _, s := c.request("/api/settings", nil); s["current"] != nil {
		t.Fatalf("own endpoint: %v", s["current"])
	}
	if st, _ := c.request("/api/provider", map[string]any{"service": "nowhere"}); st != 400 {
		t.Fatal("unknown service")
	}
}

func TestFilesAreFoundForAMentionAndADeletedSessionGoesToTrash(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	_ = os.MkdirAll(filepath.Join(c.cwd, "src"), 0o755)
	for _, f := range []string{"src/cart.py", "cartoon.txt", "other.md"} {
		_ = os.WriteFile(filepath.Join(c.cwd, f), []byte("x\n"), 0o644)
	}
	st, found := c.request("/api/files?q=cart", nil)
	got := []string{}
	for _, f := range found["files"].([]any) {
		got = append(got, filepath.ToSlash(f.(string)))
	}
	if st != 200 || strings.Join(got, ",") != "cartoon.txt,src/cart.py" {
		t.Fatalf("files: %d %v", st, got)
	}
	engine(t, controltest.Step{Text: "Hello."})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	ev := c.events(sid, "")
	c.request("/api/sessions/"+sid+"/message", map[string]any{"text": "hi there"})
	ev.wait(t, "idle")
	if st, out := c.request("/api/sessions/"+sid+"/delete", map[string]any{}); st != 200 || out["ok"] != true {
		t.Fatalf("delete: %d %v", st, out)
	}
	if st, _ := c.request("/api/sessions/"+sid, nil); st != 404 {
		t.Fatal("deleted session still opens")
	}
	if _, err := os.Stat(filepath.Join(home.TrashPath(), sid, "transcript.json")); err != nil {
		t.Fatal("not in trash")
	}
	st, trash := c.request("/api/workbench/trash", nil)
	if st != 200 || len(trash["items"].([]any)) != 1 {
		t.Fatalf("trash: %d %v", st, trash)
	}
	if st, out := c.request("/api/workbench/restore", map[string]any{"id": sid}); st != 200 || out["id"] != sid {
		t.Fatalf("restore: %d %v", st, out)
	}
	if st, _ := c.request("/api/sessions/"+sid, nil); st != 200 {
		t.Fatal("restored session does not open")
	}
	if st, _ := c.request("/api/workbench/purge", map[string]any{"id": sid, "confirm": sid}); st != 404 {
		t.Fatalf("purge of a session not in trash: %d", st)
	}
}

func TestTheSidebarListsProjectsAndOneIsAddedAndTakenOff(t *testing.T) {
	tmp := tmpHome(t)
	c := newClient(t, filepath.Join(tmp, "here"))
	there := filepath.Join(tmp, "there")
	bare := filepath.Join(tmp, "empty")
	_ = os.MkdirAll(there, 0o755)
	_ = os.MkdirAll(bare, 0o755)
	there, bare = resolveDir(there), resolveDir(bare)
	engine(t, controltest.Step{Text: "first"}, controltest.Step{Text: "second"})
	var ids []string
	for _, folder := range []string{c.cwd, there} {
		trust(t, folder)
		_, made := c.request("/api/sessions", map[string]any{"cwd": folder})
		sid := made["id"].(string)
		ids = append(ids, sid)
		ev := c.events(sid, "")
		c.request("/api/sessions/"+sid+"/message", map[string]any{"text": "hello"})
		ev.wait(t, "idle")
		time.Sleep(20 * time.Millisecond)
	}
	listed := func(q string) []string {
		_, state := c.request("/api/state"+q, nil)
		var out []string
		for _, p := range state["projects"].([]any) {
			out = append(out, p.(map[string]any)["path"].(string))
		}
		return out
	}
	if got := listed(""); strings.Join(got, "|") != there+"|"+c.cwd {
		t.Fatalf("projects: %v", got)
	}
	if st, out := c.request("/api/projects", map[string]any{"path": bare}); st != 200 || out["path"] != bare {
		t.Fatalf("add: %d %v", st, out)
	}
	if got := listed(""); got[len(got)-1] != bare {
		t.Fatalf("added: %v", got)
	}
	if st, _ := c.request("/api/projects", map[string]any{"path": filepath.Join(tmp, "nowhere")}); st != 400 {
		t.Fatal("a missing folder")
	}
	c.request("/api/projects", map[string]any{"path": there, "remove": true})
	if got := listed(""); strings.Join(got, "|") != c.cwd+"|"+bare {
		t.Fatalf("taken off: %v", got)
	}
	if got := listed("?cwd=" + url.QueryEscape(there)); !contains(got, there) {
		t.Fatalf("looking at it shows it: %v", got)
	}
	if st, _ := c.request("/api/sessions", map[string]any{"cwd": there}); st != 200 {
		t.Fatal("create")
	}
	if got := listed(""); !contains(got, there) {
		t.Fatalf("working there puts it back: %v", got)
	}
	_, found := c.request("/api/search?q=hello", nil)
	if len(found["hits"].([]any)) != 2 || found["hits"].([]any)[0].(map[string]any)["line"] != "" {
		// "hello" is each session's title
		t.Fatalf("search: %v", found["hits"])
	}
	_, found = c.request("/api/search?q=second", nil)
	hits := found["hits"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["id"] != ids[1] || hits[0].(map[string]any)["line"] != "second" {
		t.Fatalf("search in a reply: %v", hits)
	}
}

func TestAReplyBranchesIntoANewChat(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	e := engine(t, controltest.Step{Text: "One."}, controltest.Step{Text: "Two."}, controltest.Step{Text: "Three."},
		controltest.Step{Text: "Branch answer."})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	at := "/api/sessions/" + sid
	ev := c.events(sid, "")
	for k, text := range []string{"first", "second", "third"} {
		c.request(at+"/message", map[string]any{"text": text})
		ev.waitCount(t, "idle", k+1)
	}
	_ = session.SetTitle(filepath.Join(session.Dir(), sid), "Plans")
	before, _ := os.ReadFile(filepath.Join(session.Dir(), sid, "transcript.json"))
	if st, _ := c.request(at+"/branch", map[string]any{"n": 7}); st != 409 {
		t.Fatalf("branch from no reply: %d", st)
	}
	st, made := c.request(at+"/branch", map[string]any{"n": 0})
	if st != 200 || made["id"] == sid {
		t.Fatalf("branch: %d %v", st, made)
	}
	bid := made["id"].(string)
	_, opened := c.request("/api/sessions/"+bid, nil)
	var shown []string
	for _, h := range opened["history"].([]any) {
		m := h.(map[string]any)
		if m["type"] == "user" || m["type"] == "assistant" {
			shown = append(shown, m["text"].(string))
		}
	}
	if strings.Join(shown, "|") != "first|One." || opened["state"].(map[string]any)["title"] != "Plans (branch)" {
		t.Fatalf("branch: %v %v", shown, opened["state"].(map[string]any)["title"])
	}
	if after, _ := os.ReadFile(filepath.Join(session.Dir(), sid, "transcript.json")); string(after) != string(before) {
		t.Fatal("the source changed")
	}
	bev := c.events(bid, "")
	c.request("/api/sessions/"+bid+"/message", map[string]any{"text": "another way"})
	bev.wait(t, "idle")
	sent := string(e.Requests()[3])
	if !strings.Contains(sent, "One.") || !strings.Contains(sent, "another way") || strings.Contains(sent, "Two.") {
		t.Fatalf("branch request: %.500s", sent)
	}
}

func TestATerminalKeepsTheServerBusyAndItsConversationFromBeingDeleted(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	if _, ping := c.request("/api/ping", nil); ping["busy"] != false {
		t.Fatalf("ping: %v", ping)
	}
	st, term := c.request("/api/workbench/terminal", map[string]any{"session": sid, "action": "start"})
	if st != 200 {
		t.Fatalf("terminal: %d %v", st, term)
	}
	if _, ping := c.request("/api/ping", nil); ping["busy"] != true {
		t.Fatalf("ping with a terminal: %v", ping)
	}
	if st, out := c.request("/api/sessions/"+sid+"/delete", map[string]any{}); st != 409 ||
		!strings.Contains(out["error"].(string), "terminals") {
		t.Fatalf("delete with a terminal: %d %v", st, out)
	}
	c.request("/api/workbench/terminal", map[string]any{"session": sid, "action": "close", "id": term["id"]})
	if _, ping := c.request("/api/ping", nil); ping["busy"] != false {
		t.Fatalf("ping after close: %v", ping)
	}
	if st, _ := c.request("/api/sessions/"+sid+"/delete", map[string]any{}); st != 200 {
		t.Fatalf("delete: %d", st)
	}
	st, health := c.request("/api/workbench/health", nil)
	if st != 200 || health["config_ok"] != true || health["busy"] != false {
		t.Fatalf("health: %d %v", st, health)
	}
}

func TestAWorktreeSessionGetsABranchAndFolderOfItsOwn(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	if _, err := runGit(c.cwd, 20*time.Second, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(c.cwd, "a.txt"), []byte("a\n"), 0o644)
	if _, err := runGit(c.cwd, 20*time.Second, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qam", "x",
		"--allow-empty"); err != nil {
		t.Fatal(err)
	}
	trust(t, c.cwd)
	st, made := c.request("/api/sessions", map[string]any{"worktree": map[string]any{"branch": "feature/x"}})
	if st != 200 {
		t.Fatalf("worktree session: %d %v", st, made)
	}
	_, opened := c.request("/api/sessions/"+made["id"].(string), nil)
	state := opened["state"].(map[string]any)
	if state["project"] != c.cwd || !strings.HasPrefix(state["cwd"].(string), resolveDir(home.WorktreesPath())) {
		t.Fatalf("state: %v %v", state["project"], state["cwd"])
	}
	if st, out := c.request("/api/sessions", map[string]any{"worktree": map[string]any{"branch": "feature/x"}}); st != 409 {
		t.Fatalf("the same branch again: %d %v", st, out)
	}
}

func TestASessionIsExportedUnderItsTitleAndAnHTMLFileGetsAPreview(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t, controltest.Step{Text: "Hello."})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	ev := c.events(sid, "")
	c.request("/api/sessions/"+sid+"/message", map[string]any{"text": "hi there"})
	ev.wait(t, "idle")
	c.request("/api/sessions/"+sid+"/title", map[string]any{"title": "Cart: fix / tidy"})
	h, page, st := c.raw("/api/sessions/" + sid + "/export")
	if st != 200 || !strings.Contains(h.Get("Content-Disposition"), `filename="freehand-Cart-fix-tidy.html"`) ||
		!strings.Contains(string(page), "hi there") || h.Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("export: %d %v", st, h)
	}
	c.request("/api/sessions/"+sid+"/title", map[string]any{"title": "购物车 修复"})
	h, _, _ = c.raw("/api/sessions/" + sid + "/export")
	if cd := h.Get("Content-Disposition"); !strings.Contains(cd, `filename="freehand-`+sid+`.html"`) ||
		!strings.Contains(cd, "filename*=UTF-8''freehand-%E8%B4%AD%E7%89%A9%E8%BD%A6-%E4%BF%AE%E5%A4%8D.html") {
		t.Fatalf("wide name: %s", cd)
	}
	h, md, _ := c.raw("/api/sessions/" + sid + "/export?format=md")
	if !strings.HasPrefix(h.Get("Content-Type"), "text/markdown") || !strings.Contains(string(md), "Hello.") {
		t.Fatalf("markdown: %v", h)
	}
	_ = os.WriteFile(filepath.Join(c.cwd, "page.html"), []byte("<p>x</p>"), 0o644)
	st, info := c.request("/api/sessions/"+sid+"/file-preview?path=page.html", nil)
	if st != 200 || info["kind"] != "html" || !strings.HasPrefix(fmt.Sprint(info["preview_url"]), "http://127.0.0.1:") {
		t.Fatalf("preview: %d %v", st, info)
	}
}
