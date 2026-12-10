package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeAppEnv makes the test binary answer as an app server (see
// TestFakeCodexAppServer); its value says how.
const fakeAppEnv = "FREEHAND_FAKE_APP_SERVER"

// TestFakeCodexAppServer is a child program for the tests below: it answers each
// JSON line with an id the way FREEHAND_FAKE_APP_SERVER says.
func TestFakeCodexAppServer(t *testing.T) {
	mode := os.Getenv(fakeAppEnv)
	if mode == "" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	for sc.Scan() {
		var msg map[string]any
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		id, ok := msg["id"]
		if !ok {
			continue // a notification
		}
		if mode == "quit" && msg["method"] != "initialize" {
			os.Exit(0)
		}
		fmt.Fprintln(out, "not json, skipped")
		fmt.Fprintf(out, `{"id": 99, "result": {}}`+"\n") // another call's reply, skipped
		reply := map[string]any{"id": id, "result": map[string]any{"method": msg["method"], "params": msg["params"]}}
		raw, _ := json.Marshal(reply)
		fmt.Fprintln(out, string(raw))
		out.Flush()
	}
	os.Exit(0)
}

func fakeApp(mode string) []string {
	return []string{os.Args[0], "-test.run=^TestFakeCodexAppServer$"}
}

func TestCodexRPCPairsEachCallWithItsReply(t *testing.T) {
	t.Setenv(fakeAppEnv, "echo")
	got, err := codexRPC(fakeApp("echo"), []rpcCall{{"account/read", map[string]any{"refreshToken": true}},
		{"account/rateLimits/read", nil}}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("replies %v", got)
	}
	first := got[0]["result"].(map[string]any)
	if got[0]["id"] != float64(1) || first["method"] != "account/read" || first["params"].(map[string]any)["refreshToken"] != true {
		t.Fatalf("first reply %v", got[0])
	}
	second := got[1]["result"].(map[string]any)
	if second["method"] != "account/rateLimits/read" || second["params"] != nil {
		t.Fatalf("second reply %v", got[1])
	}
}

func TestCodexRPCFailsWhenTheServerStopsAnswering(t *testing.T) {
	t.Setenv(fakeAppEnv, "quit")
	_, err := codexRPC(fakeApp("quit"), []rpcCall{{"account/read", nil}}, 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "closed before it answered") {
		t.Fatalf("err %v", err)
	}
	if _, err := codexRPC([]string{os.Args[0] + "-missing"}, nil, time.Second); err == nil {
		t.Fatal("a program that does not exist answers")
	}
}

func TestCodexWindowsKeepOnlyWellFormedOnes(t *testing.T) {
	got := codexWindows(map[string]any{
		"primary":   map[string]any{"usedPercent": 140.0, "windowDurationMins": 300.0, "resetsAt": 1.8e9},
		"secondary": map[string]any{"usedPercent": -3.0, "windowDurationMins": 0.0},
		"other":     map[string]any{"usedPercent": 1.0},
	})
	if len(got) != 2 {
		t.Fatalf("windows %v", got)
	}
	p, s := got[0].(map[string]any), got[1].(map[string]any)
	if p["id"] != "primary" || p["used_percent"] != 100.0 || p["minutes"] != int64(300) || p["resets_at"] != 1.8e9 {
		t.Fatalf("primary %v", p)
	}
	if s["used_percent"] != 0.0 || s["minutes"] != nil || s["resets_at"] != nil {
		t.Fatalf("secondary %v", s)
	}
	if w := codexWindows(map[string]any{"primary": map[string]any{"usedPercent": "x"}}); len(w) != 0 {
		t.Fatalf("a percentage that is not a number: %v", w)
	}
	if w := codexWindows(nil); len(w) != 0 {
		t.Fatalf("no snapshot: %v", w)
	}
}

func TestLastLinesAndClip(t *testing.T) {
	if got := lastLines("\n a\nb\nc\nd \n", 2, 100); got != "c\nd" {
		t.Fatalf("lastLines %q", got)
	}
	if got := lastLines("ééé", 5, 2); got != "éé" {
		t.Fatalf("lastLines limit %q", got)
	}
	if got := clipRunes("añb", 2); got != "añ" {
		t.Fatalf("clipRunes %q", got)
	}
	if orNil(0.0) != "" || orNil("x") != "x" {
		t.Fatal("orNil")
	}
	if got := withBase(map[string]any{"a": 1, "b": 1}, map[string]any{"b": 2}); got["a"] != 1 || got["b"] != 2 {
		t.Fatalf("withBase %v", got)
	}
}

func TestLimitsAreReadOnceAMinuteUnlessFresh(t *testing.T) {
	calls := 0
	oldReaders, oldInstallers := limitReaders, limitInstallers
	t.Cleanup(func() {
		limitReaders, limitInstallers = oldReaders, oldInstallers
		limitsMu.Lock()
		delete(limitsCache, "test-service")
		limitsMu.Unlock()
	})
	limitReaders = map[string]func() map[string]any{"test-service": func() map[string]any {
		calls++
		return map[string]any{"state": "ok", "n": calls}
	}}
	limitInstallers = map[string]func() map[string]any{"test-service": func() map[string]any {
		return map[string]any{"ok": true}
	}}
	first := readLimits("test-service", false)
	if first["n"] != 1 || first["checked"] == nil {
		t.Fatalf("first read %v", first)
	}
	if again := readLimits("test-service", false); again["n"] != 1 || calls != 1 {
		t.Fatalf("a second read within a minute asks again: %v", again)
	}
	if fresh := readLimits("test-service", true); fresh["n"] != 2 {
		t.Fatalf("a fresh read %v", fresh)
	}
	if got := installLimits("test-service"); got["ok"] != true {
		t.Fatalf("install %v", got)
	}
	if after := readLimits("test-service", false); after["n"] != 3 {
		t.Fatalf("after an install the old reading is kept: %v", after)
	}
	if readLimits("nobody", false) != nil {
		t.Fatal("a service without a reader has limits")
	}
	if got := installLimits("nobody"); got["ok"] != false {
		t.Fatalf("install for nobody %v", got)
	}
}

func TestChatGPTLimitsWithoutCodexSayHowToGetIt(t *testing.T) {
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	t.Setenv("HOME", empty)
	t.Setenv("USERPROFILE", empty)
	got := chatgptLimits()
	if got["state"] != "missing" || got["install"] != codexInstall || got["can_install"] != false ||
		got["service"] != "ChatGPT plan" {
		t.Fatalf("limits %v", got)
	}
	if r := installCodex(); r["ok"] != false || !strings.Contains(r["detail"].(string), "npm was not found") {
		t.Fatalf("install without npm %v", r)
	}
}

func TestLimitsRowsNeedAChatGPTSignIn(t *testing.T) {
	c := benchClient(t)
	st, out := c.request("/api/workbench/limits", nil)
	if st != 200 || len(out["items"].([]any)) != 0 {
		t.Fatalf("limits without a sign-in: %d %v", st, out)
	}
	if st, out := c.request("/api/workbench/limits-install", map[string]any{"service": "chatgpt"}); st != 400 {
		t.Fatalf("an install without confirming: %d %v", st, out)
	}
}
