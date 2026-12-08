package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
)

func TestASessionIsCreatedRunAndReadBackThroughTheAPI(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	e := engine(t, controltest.Step{Command: "echo hi > made.txt && cat made.txt"},
		controltest.Step{Text: "Made **made.txt**."})
	trust(t, c.cwd)
	st, state := c.request("/api/state", nil)
	if st != 200 || state["cwd"] != c.cwd || len(state["sessions"].([]any)) != 0 {
		t.Fatalf("state: %d %v", st, state)
	}
	if state["model"] != "fake" || !containsAny(state["efforts"], state["reasoning_effort"]) &&
		len(state["efforts"].([]any)) > 0 {
		t.Fatalf("new-session model: %v %v %v", state["model"], state["reasoning_effort"], state["efforts"])
	}
	st, made := c.request("/api/sessions", map[string]any{})
	if st != 200 {
		t.Fatalf("create: %d %v", st, made)
	}
	sid := made["id"].(string)
	prompt, _ := os.ReadFile(filepath.Join(session.Dir(), sid, "prompt.md"))
	if !strings.Contains(string(prompt), session.DisplayNote) || !strings.HasSuffix(string(prompt), session.InteractiveNote) {
		t.Fatal("the web session's prompt lacks its notes")
	}
	events := c.events(sid, "")
	if st, out := c.request("/api/sessions/"+sid+"/message", map[string]any{"text": "make a file"}); st != 200 ||
		out["result"] != "started" {
		t.Fatalf("message: %d %v", st, out)
	}
	seen := events.wait(t, "idle")
	k := kinds(seen)
	if k[0] != "hello" || k[1] != "user" || !contains(k, "tool_start") || k[len(k)-2] != "turn_end" {
		t.Fatalf("events: %v", k)
	}
	text := ""
	for _, ev := range seen {
		switch ev["type"] {
		case "tool_end":
			if ev["output"] != "hi" || ev["ok"] != true {
				t.Fatalf("tool_end: %v", ev)
			}
		case "text":
			text += ev["delta"].(string)
		}
	}
	if text != "Made **made.txt**." || seen[len(seen)-2]["status"] != "replied" {
		t.Fatalf("reply %q, end %v", text, seen[len(seen)-2])
	}
	if seen[len(seen)-1]["state"].(map[string]any)["busy"] != false {
		t.Fatal("busy after idle")
	}
	for i := 2; i < len(seen); i++ {
		if seen[i]["seq"].(float64) != seen[i-1]["seq"].(float64)+1 {
			t.Fatalf("seq %v after %v", seen[i]["seq"], seen[i-1]["seq"])
		}
		if events.ids[i] != fmt.Sprint(seen[i]["seq"]) {
			t.Fatalf("id line %q for seq %v", events.ids[i], seen[i]["seq"])
		}
	}
	if b, _ := os.ReadFile(filepath.Join(c.cwd, "made.txt")); string(b) != "hi\n" {
		t.Fatalf("made.txt: %q", b)
	}
	first := string(e.Requests()[0])
	if !strings.Contains(first, `<context>\n<environment>`) || !strings.Contains(first, "make a file") {
		t.Fatalf("first request: %.300s", first)
	}

	st, data := c.request("/api/sessions/"+sid, nil)
	h := data["history"].([]any)
	var hk []string
	for _, x := range h {
		hk = append(hk, x.(map[string]any)["type"].(string))
	}
	if st != 200 || strings.Join(hk, ",") != "user,tool,assistant,changes" {
		t.Fatalf("history: %d %v", st, hk)
	}
	if h[1].(map[string]any)["output"] != "hi" || h[2].(map[string]any)["text"] != "Made **made.txt**." {
		t.Fatalf("history: %v", h)
	}
	files := h[3].(map[string]any)["files"].([]any)
	if files[0].(map[string]any)["path"] != "made.txt" {
		t.Fatalf("changes: %v", files)
	}
	at0, at1 := h[0].(map[string]any)["at"].(float64), h[1].(map[string]any)["at"].(float64)
	if at0 < 1e9 || at1 < at0 {
		t.Fatalf("times: %v %v", at0, at1)
	}
	s := data["state"].(map[string]any)
	if s["title"] != "make a file" || s["model_calls"] != 2.0 || s["model"] != "fake" {
		t.Fatalf("state: %v", s)
	}
	_, state = c.request("/api/state", nil)
	if list := state["sessions"].([]any); len(list) != 1 || list[0].(map[string]any)["id"] != sid {
		t.Fatalf("listed: %v", state["sessions"])
	}
}

func containsAny(list any, v any) bool {
	l, _ := list.([]any)
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestANewFolderIsAskedAboutAndNoCredentialsIsSaidBeforeATurn(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	st, out := c.request("/api/sessions", map[string]any{})
	if st != 409 || out["code"] != "needs_trust" || out["project"] != c.cwd {
		t.Fatalf("untrusted: %d %v", st, out)
	}
	if st, out := c.request("/api/trust", map[string]any{"trusted": false}); st != 200 || out["ok"] != true {
		t.Fatalf("trust: %d %v", st, out)
	}
	if tr, ok := session.Trust(c.cwd); !ok || tr {
		t.Fatal("untrusted not kept")
	}
	st, made := c.request("/api/sessions", map[string]any{})
	if st != 200 {
		t.Fatalf("create: %d %v", st, made)
	}
	sid := made["id"].(string)
	st, out = c.request("/api/sessions/"+sid+"/message", map[string]any{"text": "hello"})
	if st != 409 || !strings.Contains(out["error"].(string), "freehand login") || out["code"] != "refused" {
		t.Fatalf("no credentials: %d %v", st, out)
	}
	_, data := c.request("/api/sessions/"+sid, nil)
	if len(data["history"].([]any)) != 0 || data["state"].(map[string]any)["busy"] != false {
		t.Fatalf("after refusal: %v", data)
	}
	for _, bad := range []string{"nope", "..", "%2e%2e"} {
		if st, _ := c.request("/api/sessions/"+bad, nil); st != 404 {
			t.Fatalf("%s: %d", bad, st)
		}
	}
}

func TestThePageComesInTheChosenTheme(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	page := func() string { _, b, _ := c.raw("/"); return string(b) }
	if !strings.Contains(page(), `<html lang="en" data-theme="dark">`) {
		t.Fatal("not dark by default")
	}
	if _, st := c.request("/api/state", nil); st["theme"] != "dark" {
		t.Fatalf("theme %v", st["theme"])
	}
	for theme, want := range map[string]string{"light": `data-theme="light"`, "dark": `data-theme="dark"`} {
		if err := config.SaveSetting("web_theme", theme); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(page(), want) {
			t.Fatalf("%s: not themed", theme)
		}
	}
	_ = config.SaveSetting("web_theme", "system")
	if strings.Contains(page(), "data-theme") {
		t.Fatal("system theme is set on the page")
	}
}

func TestEveryFileOfThePageIsServed(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	_, page, _ := c.raw("/")
	for _, name := range []string{"app.css", "app.js", "md.js", "timeline.js", "favicon.svg", "logo-on-light.svg",
		"logo-on-dark.svg"} {
		if !strings.Contains(string(page), name) {
			t.Fatalf("the page does not name %s", name)
		}
	}
	for name, kind := range map[string]string{"md.js": "text/javascript; charset=utf-8",
		"timeline.js": "text/javascript; charset=utf-8", "app.css": "text/css; charset=utf-8",
		"logo-on-dark.svg": "image/svg+xml"} {
		h, body, st := c.raw("/" + name)
		if st != 200 || h.Get("Content-Type") != kind || len(body) < 1000 || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: %d %s %d", name, st, h.Get("Content-Type"), len(body))
		}
	}
	_, css, _ := c.raw("/app.css")
	if m := regexp.MustCompile(`url\((?:[^"#]|"[^d])`).FindString(string(css)); m != "" {
		t.Fatalf("app.css loads %s", m)
	}
	for _, missing := range []string{"/server.py", "/file-icons.LICENSE", "/static/app.js"} {
		if _, _, st := c.raw(missing); st != 404 {
			t.Fatalf("%s: %d", missing, st)
		}
	}
}

func TestATurnIsStoppedAndAMessageSentMeanwhileIsGivenBack(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	e := engine(t, controltest.Step{Command: "echo begun; sleep 30"}, controltest.Step{Text: "never said"})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	at := "/api/sessions/" + made["id"].(string)
	events := c.events(made["id"].(string), "")
	c.request(at+"/message", map[string]any{"text": "wait a while"})
	events.wait(t, "tool_output")
	if st, out := c.request(at+"/message", map[string]any{"text": "and then this"}); st != 200 || out["result"] != "queued" {
		t.Fatalf("queued: %d %v", st, out)
	}
	_, data := c.request(at, nil)
	if q := data["state"].(map[string]any)["queued"].([]any); len(q) != 1 || q[0] != "and then this" {
		t.Fatalf("queued: %v", q)
	}
	if st, out := c.request(at+"/interrupt", map[string]any{}); st != 200 || out["ok"] != true {
		t.Fatalf("interrupt: %d %v", st, out)
	}
	seen := events.wait(t, "idle")
	var end map[string]any
	for _, ev := range seen {
		if ev["type"] == "turn_end" {
			end = ev
		}
	}
	if end["status"] != "interrupted" || fmt.Sprint(end["not_sent"]) != "[and then this]" {
		t.Fatalf("turn_end: %v", end)
	}
	last := seen[len(seen)-1]["state"].(map[string]any)
	if last["busy"] != false || len(last["queued"].([]any)) != 0 {
		t.Fatalf("state: %v", last)
	}
	if n := len(e.Requests()); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

func TestMessageModes(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	_, st := c.request("/api/state", nil)
	if fmt.Sprint(st["message_modes"]) != "[steer queue]" {
		t.Fatalf("modes: %v", st["message_modes"])
	}
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	if code, _ := c.request("/api/sessions/"+made["id"].(string)+"/message",
		map[string]any{"text": "hello", "mode": "unknown"}); code != 400 {
		t.Fatalf("unknown mode: %d", code)
	}
}

func TestAStreamResumesFromLastEventID(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t, controltest.Step{Text: "one"}, controltest.Step{Text: "two"})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	first := c.events(sid, "")
	c.request("/api/sessions/"+sid+"/message", map[string]any{"text": "first"})
	seen := first.wait(t, "idle")
	first.close()
	mid := seen[2]["seq"].(float64)
	again := c.events(sid, fmt.Sprint(mid))
	hello := again.events()[0]
	if hello["resumed"] != true || hello["seq"] != seen[len(seen)-1]["seq"] {
		t.Fatalf("hello: %v", hello)
	}
	got := again.wait(t, "idle")
	if len(got)-1 != len(seen)-3 || got[1]["seq"].(float64) != mid+1 {
		t.Fatalf("replayed %v after %v", kinds(got), mid)
	}
	again.close()
	// a number this server never gave: a plain hello, the page reads the session again
	fresh := c.events(sid, "99999")
	if h := fresh.events()[0]; h["resumed"] != false || h["state"] == nil {
		t.Fatalf("hello: %v", h)
	}
	// ?after= works where a header cannot be set
	req, _ := http.NewRequest(http.MethodGet, c.base+"/api/sessions/"+sid+"/events?after=0", nil)
	req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	resp.Body.Close()
	if !strings.Contains(string(buf[:n]), `"resumed":true`) {
		t.Fatalf("after=0: %s", buf[:n])
	}
}

func TestTitleFlagsAndDelete(t *testing.T) {
	tmp := tmpHome(t)
	c := newClient(t, filepath.Join(tmp, "work"))
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	at := "/api/sessions/" + sid
	other := c.events(sid, "")
	if st, out := c.request(at+"/title", map[string]any{"title": "  a   new\nname "}); st != 200 ||
		out["state"].(map[string]any)["title"] != "a new name" {
		t.Fatalf("title: %d %v", st, out)
	}
	if st, out := c.request(at+"/flag", map[string]any{"name": "pinned", "on": true}); st != 200 ||
		out["state"].(map[string]any)["pinned"] != true {
		t.Fatalf("pin: %d %v", st, out)
	}
	if st, out := c.request(at+"/flag", map[string]any{"name": "archived", "on": true}); st != 200 ||
		out["state"].(map[string]any)["pinned"] != false || out["state"].(map[string]any)["archived"] != true {
		t.Fatalf("archive: %d %v", st, out)
	}
	if st, _ := c.request(at+"/flag", map[string]any{"name": "hidden", "on": true}); st != 400 {
		t.Fatalf("unknown flag: %d", st)
	}
	other.wait(t, "flags")
	if k := kinds(other.events()); !contains(k, "title") {
		t.Fatalf("other tab: %v", k)
	}
	if st, out := c.request(at+"/delete", map[string]any{}); st != 200 || out["ok"] != true {
		t.Fatalf("delete: %d %v", st, out)
	}
	other.wait(t, "deleted")
	if _, err := os.Stat(filepath.Join(home.TrashPath(), sid, "session.json")); err != nil {
		t.Fatalf("not in the trash: %v", err)
	}
	if st, _ := c.request(at, nil); st != 404 {
		t.Fatalf("deleted session: %d", st)
	}
}

func TestWorkbenchRoutesAreMountedBehindTheSameChecks(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	c.srv.Workbench = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"path": r.URL.Path, "method": r.Method})
	})
	if st, out := c.request("/api/workbench/limits", nil); st != 200 || out["path"] != "/api/workbench/limits" {
		t.Fatalf("get: %d %v", st, out)
	}
	if st, out := c.request("/api/workbench/restore", map[string]any{}); st != 200 || out["method"] != "POST" {
		t.Fatalf("post: %d %v", st, out)
	}
	if st, _ := c.request("/api/workbench/limits", nil, opts{noToken: true}); st != 403 {
		t.Fatalf("no token: %d", st)
	}
	c.srv.Workbench = nil
	if st, _ := c.request("/api/workbench/limits", nil); st != 404 {
		t.Fatalf("without a workbench: %d", st)
	}
}
