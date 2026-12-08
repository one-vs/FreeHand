package server

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
)

func TestMCPServersAreAddedReplacedAndRemovedFromSettings(t *testing.T) {
	tmp := tmpHome(t)
	c := newClient(t, filepath.Join(tmp, "work"))
	code, out := c.request("/api/mcp", map[string]any{"name": "files", "command_line": `npx -y "some server" ~/notes`,
		"pairs_line": "TOKEN=a=b"})
	if code != 200 || out["mcp"] == nil {
		t.Fatalf("add: %d %v", code, out)
	}
	got := config.LoadSettings().GetPath(config.Path("mcp_servers", "files"))
	if got.Get("command").String() != "npx" || got.Get("args.1").String() != "some server" ||
		got.Get("env.TOKEN").String() != "a=b" {
		t.Fatalf("saved %s", got.Raw)
	}
	if code, _ := c.request("/api/mcp", map[string]any{"name": "files", "url": "https://mcp.test/x"}); code != 200 {
		t.Fatalf("replace: %d", code)
	}
	if u := config.LoadSettings().GetPath(config.Path("mcp_servers", "files", "url")).String(); u != "https://mcp.test/x" {
		t.Fatalf("not replaced: %q", u)
	}
	for _, bad := range []map[string]any{{"name": "-x", "command_line": "a"}, {"name": "x", "command_line": `a "b`},
		{"name": "x", "command_line": "a", "pairs_line": "NOVALUE"}, {"name": "x", "command_line": ""}} {
		if code, _ := c.request("/api/mcp", bad); code != 400 {
			t.Fatalf("%v: %d, want 400", bad, code)
		}
	}
	if code, _ := c.request("/api/mcp", map[string]any{"name": "files", "remove": true}); code != 200 {
		t.Fatalf("remove: %d", code)
	}
	if config.LoadSettings().GetPath(config.Path("mcp_servers", "files")).Exists() {
		t.Fatal("not removed")
	}
	if code, _ := c.request("/api/mcp/files/tools", nil); code != 404 {
		t.Fatalf("tools of a removed server: %d", code)
	}
}

func TestShellWords(t *testing.T) {
	got, err := shellWords(`a 'b c' "d \"e\" \x" f\ g ''`)
	if err != nil || !slices.Equal(got, []string{"a", "b c", `d "e" \x`, "f g", ""}) {
		t.Fatalf("%q %v", got, err)
	}
}

func TestIntArgTakesWhatHistoryHolds(t *testing.T) {
	for _, v := range []any{3, int64(3), 3.0, "3"} {
		if intArg(v, -1) != 3 {
			t.Fatalf("%T %v", v, v)
		}
	}
}
