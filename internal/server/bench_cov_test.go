package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
)

func benchClient(t *testing.T) *client {
	t.Helper()
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t)
	trust(t, c.cwd)
	return c
}

func TestWorkbenchHealthAndUnknownActions(t *testing.T) {
	c := benchClient(t)
	st, out := c.request("/api/workbench/health", nil)
	if st != 200 || out["config_ok"] != true || out["home"] != home.Dir() || out["busy"] != false {
		t.Fatalf("health: %d %v", st, out)
	}
	if st, _ := c.request("/api/workbench/nothing-here", nil); st != 404 {
		t.Fatalf("unknown GET action: %d", st)
	}
	if st, _ := c.request("/api/workbench/nothing-here", map[string]any{}); st != 404 {
		t.Fatalf("unknown POST action: %d", st)
	}
	if st, out := c.request("/api/workbench/advanced", []any{1}); st != 400 || out["code"] != "workbench" {
		t.Fatalf("a body that is not an object: %d %v", st, out)
	}
	st, out = c.request("/api/workbench/model-metadata?model="+strings.Repeat("m", 501), nil)
	if st != 400 {
		t.Fatalf("a model ID past the limit: %d %v", st, out)
	}
	st, out = c.request("/api/workbench/model-metadata?model=claude-haiku-4-5", nil)
	if st != 200 || out["model"] != "claude-haiku-4-5" || out["metadata"].(map[string]any)["context_window"] == nil {
		t.Fatalf("model-metadata: %d %v", st, out)
	}
	if st, out := c.request("/api/workbench/model-metadata", nil); st != 200 || out["model"] != "" {
		t.Fatalf("model-metadata without a model: %d %v", st, out)
	}
}

func TestAdvancedSettingsAreCheckedAndSaved(t *testing.T) {
	c := benchClient(t)
	post := func(values map[string]any) (int, map[string]any) {
		t.Helper()
		return c.request("/api/workbench/advanced", map[string]any{"values": values})
	}
	for _, bad := range []map[string]any{
		{"workdir": "/"},
		{"provider": "carrier-pigeon"},
		{"auth": "magic"},
		{"api_key_env": "lower case"},
		{"api_base": "ftp://x"},
		{"api_base": "http://example.com/v1"},
		{"api_base": "https://user:pw@example.com"},
		{"api_base": "https://example.com/v1?key=1"},
		{"gateway": map[string]any{"api_base": "https://gw.example", "other": 1}},
		{"gateway": map[string]any{"api_base": "https://gw.example", "accounts": map[string]any{"a": 1}}},
		{"gateway": map[string]any{"api_base": "https://gw.example", "api_key_env": "9BAD"}},
		{"gateway": map[string]any{"api_base": "https://gw.example", "anthropic_api_base": "http://far.example"}},
		{"service_tier": "two words"},
		{"service_tier": ""},
		{"context_window": 1.5},
		{"context_window": 0},
		{"max_output_tokens": "many"},
		{"model_options": map[string]any{"m": map[string]any{"temperature": 1}}},
		{"model_options": map[string]any{"m": map[string]any{"context_window": -1}}},
		{"model_options": []any{}},
		{"request_extra": "x"},
		{"bash_timeout_s": 0},
		{"retry_budget_s": 90000},
		{"request_max_retries": 101},
		{"stream_idle_timeout_ms": 0},
		{"unbounded_connection_retries": "yes"},
		{"compaction": "always"},
		{"model": strings.Repeat("m", 1001)},
	} {
		if st, out := post(bad); st != 400 {
			t.Fatalf("%v accepted: %d %v", bad, st, out)
		}
	}
	good := map[string]any{
		"model": "m-1", "reasoning_effort": "low", "api_base": "http://127.0.0.1:9/v1", "api_key_env": "MY_KEY",
		"auth": "api_key", "service_tier": "flex", "context_window": 64000, "max_output_tokens": 4096,
		"request_extra": map[string]any{"x": 1}, "bash_timeout_s": 30, "retry_budget_s": 60.5,
		"request_max_retries": 2, "stream_max_retries": 0, "stream_idle_timeout_ms": 1000,
		"unbounded_connection_retries": true,
		"model_options":                map[string]any{"m-1": map[string]any{"context_window": 1000, "reasoning_effort": "high"}},
		"gateway": map[string]any{"api_base": "https://gw.example/v1", "api_key_env": "GW_KEY",
			"accounts": map[string]any{"claude-": "team"}, "anthropic_api_base": "https://gw.example/anthropic"},
	}
	if st, out := post(good); st != 200 || out["ok"] != true {
		t.Fatalf("good settings: %d %v", st, out)
	}
	s := config.LoadSettings()
	if s.String("model") != "m-1" || s.Get("context_window").Int() != 64000 || s.Get("retry_budget_s").Float() != 60.5 ||
		s.GetPath("gateway.accounts.claude-").String() != "team" {
		t.Fatalf("settings: %s", s.Bytes())
	}
	st, out := c.request("/api/workbench/advanced", nil)
	values := out["values"].(map[string]any)
	if st != 200 || values["model"] != "m-1" || values["service_tier"] != "flex" {
		t.Fatalf("advanced GET: %d %v", st, out)
	}
	if st, _ := post(map[string]any{"service_tier": nil}); st != 200 {
		t.Fatalf("clearing a setting: %d", st)
	}
	if config.LoadSettings().Has("service_tier") {
		t.Fatal("a cleared setting stays")
	}
	if st, _ := c.request("/api/workbench/advanced", map[string]any{"values": "x"}); st != 400 {
		t.Fatalf("values that are not an object: %d", st)
	}
}

func TestSkillsAreWrittenReplacedAndRemoved(t *testing.T) {
	c := benchClient(t)
	post := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		return c.request("/api/workbench/skill", body)
	}
	if st, _ := post(map[string]any{"name": "../up", "text": "x"}); st != 400 {
		t.Fatalf("a name with a path: %d", st)
	}
	if st, _ := post(map[string]any{"name": "s1", "text": ""}); st != 400 {
		t.Fatalf("an empty skill: %d", st)
	}
	if st, out := post(map[string]any{"name": "s1", "text": "---\nname: s1\n---\nfirst"}); st != 200 {
		t.Fatalf("new skill: %d %v", st, out)
	}
	if st, _ := post(map[string]any{"name": "s1", "text": "second"}); st != 409 {
		t.Fatalf("an existing skill overwritten without asking: %d", st)
	}
	if st, _ := post(map[string]any{"name": "s1", "text": "second", "replace": true}); st != 200 {
		t.Fatalf("replace: %d", st)
	}
	st, out := c.request("/api/workbench/skills", nil)
	items := out["items"].([]any)
	if st != 200 || len(items) != 1 || items[0].(map[string]any)["text"] != "second" {
		t.Fatalf("skills: %d %v", st, out)
	}
	if st, _ := post(map[string]any{"name": "s1", "remove": true}); st != 400 {
		t.Fatalf("remove without confirming: %d", st)
	}
	if st, _ := post(map[string]any{"name": "s1", "remove": true, "confirm": true}); st != 200 {
		t.Fatalf("remove: %d", st)
	}
	if _, err := os.Stat(filepath.Join(home.Dir(), "skills", "s1", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatal("the skill file is still there")
	}
}

func TestAnEndpointKeyIsSavedAndRemoved(t *testing.T) {
	c := benchClient(t)
	if st, _ := c.request("/api/workbench/endpoint-key", map[string]any{"name": "lower", "key": "k"}); st != 400 {
		t.Fatalf("a lower-case name: %d", st)
	}
	if st, _ := c.request("/api/workbench/endpoint-key", map[string]any{"name": "MY_KEY", "key": "   "}); st != 400 {
		t.Fatalf("a blank key: %d", st)
	}
	if st, _ := c.request("/api/workbench/endpoint-key", map[string]any{"name": "MY_KEY", "key": " sk-123 "}); st != 200 {
		t.Fatalf("save: %d", st)
	}
	if got := auth.NewStore().APIKeys()["MY_KEY"]; got != "sk-123" {
		t.Fatalf("saved key %q", got)
	}
	if st, _ := c.request("/api/workbench/endpoint-key", map[string]any{"name": "MY_KEY", "key": nil}); st != 200 {
		t.Fatalf("remove: %d", st)
	}
	if _, ok := auth.NewStore().APIKeys()["MY_KEY"]; ok {
		t.Fatal("the key is still saved")
	}
}

func TestABrokenConfigIsSetAsideOnlyWhenBroken(t *testing.T) {
	c := benchClient(t)
	if st, _ := c.request("/api/workbench/repair-config", map[string]any{"confirm": true}); st != 400 {
		t.Fatalf("a good config reset: %d", st)
	}
	if err := os.WriteFile(config.SettingsPath(), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, health := c.request("/api/workbench/health", nil)
	if health["config_ok"] != false || health["config_error"] == nil {
		t.Fatalf("health with a broken config: %v", health)
	}
	if st, _ := c.request("/api/workbench/repair-config", map[string]any{}); st != 400 {
		t.Fatalf("reset without confirming: %d", st)
	}
	st, out := c.request("/api/workbench/repair-config", map[string]any{"confirm": true})
	if st != 200 {
		t.Fatalf("reset: %d %v", st, out)
	}
	if b, err := os.ReadFile(out["backup"].(string)); err != nil || string(b) != "{broken" {
		t.Fatalf("backup %q %v", b, err)
	}
	if _, err := config.ReadSettings(); err != nil {
		t.Fatalf("config after the reset: %v", err)
	}
}

func TestATrashedSessionIsRestoredOrPurged(t *testing.T) {
	c := benchClient(t)
	trashOne := func() string {
		t.Helper()
		_, made := c.request("/api/sessions", map[string]any{})
		sid := made["id"].(string)
		if st, _ := c.request("/api/sessions/"+sid+"/delete", map[string]any{}); st != 200 {
			t.Fatalf("delete %s: %d", sid, st)
		}
		return sid
	}
	a, b := trashOne(), trashOne()
	st, out := c.request("/api/workbench/trash", nil)
	if st != 200 || len(out["items"].([]any)) != 2 {
		t.Fatalf("trash: %d %v", st, out)
	}
	if st, _ := c.request("/api/workbench/restore", map[string]any{"id": "../x"}); st != 400 {
		t.Fatalf("a bad entry name: %d", st)
	}
	if st, _ := c.request("/api/workbench/restore", map[string]any{"id": "no-such"}); st != 404 {
		t.Fatalf("a missing entry: %d", st)
	}
	if st, out := c.request("/api/workbench/restore", map[string]any{"id": a}); st != 200 || out["id"] != a {
		t.Fatalf("restore: %d %v", st, out)
	}
	if _, err := os.Stat(filepath.Join(session.Dir(), a, session.TrashedAt)); !os.IsNotExist(err) {
		t.Fatal("a restored session keeps its trash mark")
	}
	if _, ok := session.ReadInfo(filepath.Join(session.Dir(), a)); !ok {
		t.Fatal("the restored session cannot be read")
	}
	if st, _ := c.request("/api/workbench/purge", map[string]any{"id": b, "confirm": "wrong"}); st != 400 {
		t.Fatalf("purge without the ID typed: %d", st)
	}
	if st, _ := c.request("/api/workbench/purge", map[string]any{"id": b, "confirm": b}); st != 200 {
		t.Fatalf("purge: %d", st)
	}
	if _, err := os.Stat(filepath.Join(home.TrashPath(), b)); !os.IsNotExist(err) {
		t.Fatal("the purged session is still in the trash")
	}
	if st, out := c.request("/api/workbench/trash", nil); st != 200 || len(out["items"].([]any)) != 0 {
		t.Fatalf("trash after: %d %v", st, out)
	}
}

func TestAWorkspaceIsRemovedOnlyWhenNoSessionOwnsIt(t *testing.T) {
	c := benchClient(t)
	owned := filepath.Join(home.WorkspacesPath(), "owned")
	free := filepath.Join(home.WorkspacesPath(), "free")
	put(t, filepath.Join(free, "f.txt"), []byte("12345"))
	put(t, filepath.Join(owned, "g.txt"), []byte("1"))
	if _, err := session.Create(owned, session.CreateOptions{NoProject: true}); err != nil {
		t.Fatal(err)
	}
	st, out := c.request("/api/workbench/workspaces", nil)
	if st != 200 {
		t.Fatalf("workspaces: %d %v", st, out)
	}
	rows := map[string]map[string]any{}
	for _, r := range out["items"].([]any) {
		m := r.(map[string]any)
		rows[m["id"].(string)] = m
	}
	if rows["free"]["bytes"] != float64(5) || rows["free"]["files"] != float64(1) || len(rows["free"]["owners"].([]any)) != 0 {
		t.Fatalf("free workspace: %v", rows["free"])
	}
	if len(rows["owned"]["owners"].([]any)) != 1 {
		t.Fatalf("owned workspace: %v", rows["owned"])
	}
	if st, _ := c.request("/api/workbench/cleanup", map[string]any{"id": "owned", "confirm": "owned"}); st != 409 {
		t.Fatalf("an owned workspace removed: %d", st)
	}
	if st, _ := c.request("/api/workbench/cleanup", map[string]any{"id": "free", "confirm": "nope"}); st != 400 {
		t.Fatalf("removed without the ID typed: %d", st)
	}
	if st, _ := c.request("/api/workbench/cleanup", map[string]any{"id": "../..", "confirm": ".."}); st == 200 {
		t.Fatal("a folder outside the workspaces removed")
	}
	if st, _ := c.request("/api/workbench/cleanup", map[string]any{"id": "free", "confirm": "free"}); st != 200 {
		t.Fatalf("cleanup: %d", st)
	}
	if _, err := os.Stat(free); !os.IsNotExist(err) {
		t.Fatal("the workspace is still there")
	}
}

func TestUsageListsSessionsWithTheirCost(t *testing.T) {
	c := benchClient(t)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	d := home.SessionPath(sid)
	if err := session.SaveMessages(d, []session.Message{{Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	put(t, home.Session(d).Meta(), []byte(`{"turn":1,"status":"idle","cost_usd":0.5,"input_tokens":10,"output_tokens":2,"model_calls":1}`))
	put(t, filepath.Join(d, ".state", "workbench.json"), []byte(`{"outcome":"replied","summary":"all done"}`))
	for _, action := range []string{"usage", "tasks"} {
		st, out := c.request("/api/workbench/"+action, nil)
		if st != 200 || !strings.Contains(out["note"].(string), "estimates") {
			t.Fatalf("%s: %d %v", action, st, out)
		}
		var row map[string]any
		for _, r := range out["items"].([]any) {
			if r.(map[string]any)["id"] == sid {
				row = r.(map[string]any)
			}
		}
		if row == nil || row["cost"] != 0.5 || row["input"] != float64(10) || row["status"] != "replied" ||
			row["summary"] != "all done" || row["busy"] != false {
			t.Fatalf("%s row: %v", action, row)
		}
	}
	// a turn that never ended: the outcome kept is an earlier one's
	put(t, home.Session(d).Meta(), []byte(`{"turn":2,"status":"running","cost_usd":0.5,"input_tokens":10}`))
	_, out := c.request("/api/workbench/usage", nil)
	for _, r := range out["items"].([]any) {
		if m := r.(map[string]any); m["id"] == sid && (m["status"] != "interrupted" || m["summary"] != "") {
			t.Fatalf("a turn that stopped without an outcome: %v", m)
		}
	}
}

func TestSaveAsCopiesAFileOrAFolderWithoutGit(t *testing.T) {
	c := benchClient(t)
	put(t, filepath.Join(c.cwd, "dir", "a.txt"), []byte("A"))
	put(t, filepath.Join(c.cwd, "dir", ".git", "HEAD"), []byte("ref"))
	put(t, filepath.Join(c.cwd, "dir", "deep", "b.txt"), []byte("B"))
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	out := t.TempDir()
	save := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		body["session"] = sid
		return c.request("/api/workbench/save-as", body)
	}
	if st, _ := save(map[string]any{"path": "dir", "destination": "relative/x"}); st != 400 {
		t.Fatalf("a relative destination: %d", st)
	}
	if st, _ := save(map[string]any{"path": "dir", "destination": out}); st != 409 {
		t.Fatalf("an existing destination: %d", st)
	}
	if st, _ := save(map[string]any{"path": "dir", "destination": filepath.Join(out, "no", "parent")}); st != 400 {
		t.Fatalf("a destination without a parent: %d", st)
	}
	if st, _ := save(map[string]any{"path": "../..", "destination": filepath.Join(out, "x")}); st != 403 {
		t.Fatalf("a source outside the folder: %d", st)
	}
	if st, _ := c.request("/api/workbench/save-as", map[string]any{"path": "dir", "destination": out}); st != 409 {
		t.Fatalf("no session: %d", st)
	}
	target := filepath.Join(out, "copy")
	if st, res := save(map[string]any{"path": "dir", "destination": target}); st != 200 || res["path"] != resolveDir(target) {
		t.Fatalf("save folder: %d %v", st, res)
	}
	if b, _ := os.ReadFile(filepath.Join(target, "deep", "b.txt")); string(b) != "B" {
		t.Fatal("the nested file was not copied")
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git was copied")
	}
	one := filepath.Join(out, "one.txt")
	if st, _ := save(map[string]any{"path": filepath.Join("dir", "a.txt"), "destination": one}); st != 200 {
		t.Fatalf("save file: %d", st)
	}
	if b, _ := os.ReadFile(one); string(b) != "A" {
		t.Fatalf("copied file %q", b)
	}
	if st, _ := c.request("/api/workbench/promote", map[string]any{"session": sid, "path": ".",
		"destination": filepath.Join(out, "p")}); st != 400 {
		t.Fatalf("a project promoted: %d", st)
	}
}

func TestANoProjectWorkspaceIsPromotedByCopyOrMove(t *testing.T) {
	c := benchClient(t)
	_, made := c.request("/api/sessions", map[string]any{"no_project": true})
	sid, _ := made["id"].(string)
	if sid == "" {
		t.Skipf("a session without a project: %v", made)
	}
	in, _ := session.ReadInfo(home.SessionPath(sid))
	if in.Project != "" {
		t.Skipf("the session has project %q", in.Project)
	}
	put(t, filepath.Join(in.Cwd, "w.txt"), []byte("W"))
	out := t.TempDir()
	st, res := c.request("/api/workbench/promote", map[string]any{"session": sid, "path": ".",
		"destination": filepath.Join(out, "copied")})
	if st != 200 || res["original_kept"] != true || res["needs_trust"] != true {
		t.Fatalf("promote by copy: %d %v", st, res)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "copied", "w.txt")); string(b) != "W" {
		t.Fatal("not copied")
	}
	if st, _ := c.request("/api/workbench/promote", map[string]any{"session": sid, "path": ".",
		"destination": filepath.Join(out, "moved"), "move": true}); st != 400 {
		t.Fatalf("a move without confirming: %d", st)
	}
	st, res = c.request("/api/workbench/promote", map[string]any{"session": sid, "path": ".",
		"destination": filepath.Join(out, "moved"), "move": true, "confirm": true})
	if st != 200 || res["original_kept"] != false {
		t.Fatalf("promote by move: %d %v", st, res)
	}
	if _, err := os.Stat(filepath.Join(in.Cwd, "w.txt")); !os.IsNotExist(err) {
		t.Fatal("the moved file is still in the workspace")
	}
	if b, _ := os.ReadFile(filepath.Join(out, "moved", "w.txt")); string(b) != "W" {
		t.Fatal("not moved")
	}
}
