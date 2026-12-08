package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestACPCreatesASessionThroughTheBackend(t *testing.T) {
	e := newEnv(t)
	line := func(id int, method string, params any) string {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		return string(raw) + "\n"
	}
	in := line(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}) +
		line(2, "session/new", map[string]any{"cwd": e.cwd, "mcpServers": []any{}})
	rc, out, errs := e.run(t, in, "acp")
	if rc != 0 {
		t.Fatalf("rc=%d err=%q", rc, errs)
	}
	var sid string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if g := gjson.Parse(l); g.Get("id").Int() == 2 {
			sid = g.Get("result.sessionId").String()
		}
	}
	if sid == "" {
		t.Fatalf("no session: %s", out)
	}
}
