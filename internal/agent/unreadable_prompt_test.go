package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/assets"
	"github.com/one-vs/freehand-go/internal/provider"
)

// newEngineServer serves e until the test ends and returns its address.
func newEngineServer(t *testing.T, e *engine) string {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return srv.URL
}

// unstartedSession makes a session against e whose agent is not started yet; the
// local-engine profile when static, the cloud profile otherwise.
func unstartedSession(t *testing.T, e *engine, static bool) (*Agent, string) {
	t.Helper()
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	srv := newEngineServer(t, e)
	session := filepath.Join(tmp, "s")
	work := filepath.Join(tmp, "work")
	for _, d := range []string{session, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := map[string]any{"provider": provider.Chat, "api_base": srv + "/v1", "model": "fake", "workdir": work,
		"api_key_env": nil, "stream": false, "kv_retry_max": 0, "bash_timeout_s": 30}
	if static {
		cfg["profile"] = ProfileLocalEngine
		cfg["lora_adapter"] = "coder-1"
	}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(session, "config.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(session, "task.md"), []byte("say hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := New(session)
	if err != nil {
		t.Fatal(err)
	}
	a.User = "tester"
	a.Credentials = func(context.Context, bool) (provider.Credentials, error) {
		return provider.Credentials{Kind: "none"}, nil
	}
	a.RetrySleep = func(context.Context, time.Duration) error { return nil }
	return a, session
}

// checkUnreadablePrompt starts a and runs it while its prompt.md cannot be read:
// both fail naming prompt.md, and the model is never asked.
func checkUnreadablePrompt(t *testing.T, a *Agent, e *engine, static bool) {
	t.Helper()
	_, err := a.Start()
	if err == nil || !strings.Contains(err.Error(), "prompt.md") {
		t.Errorf("Start: %v, want an error naming prompt.md", err)
	}
	t.Logf("Start: %v", err)
	if a.Profile.StaticPrompt != static {
		t.Errorf("profile %+v, static prompt want %v", a.Profile, static)
	}
	code, err := a.Run(context.Background())
	if code != 1 || err == nil || !strings.Contains(err.Error(), "prompt.md") {
		t.Errorf("Run: %d %v, want 1 and an error naming prompt.md", code, err)
	}
	if reqs := e.requests(); len(reqs) != 0 {
		t.Errorf("%d requests went to the model; the first:\n%s", len(reqs), reqs[0])
	}
}

// A prompt.md that is there but cannot be read (here a directory of that name,
// unreadable as a file on every system) stops Start and Run before any request,
// and is left as it is.
func testUnreadablePromptDirectory(t *testing.T, static bool) {
	e := &engine{script: func(int, []byte) (int, string) { return 200, chatReply("hello", 10) }}
	a, session := unstartedSession(t, e, static)
	p := filepath.Join(session, "prompt.md")
	inside := filepath.Join(p, "keep.txt")
	want := []byte("left as it is\n")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, want, 0o644); err != nil {
		t.Fatal(err)
	}
	checkUnreadablePrompt(t, a, e, static)
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		t.Errorf("prompt.md is no longer the directory: %v %v", fi, err)
	}
	if got, err := os.ReadFile(inside); err != nil || !bytes.Equal(got, want) {
		t.Errorf("prompt.md changed: %q %v", got, err)
	}
	if entries, err := os.ReadDir(p); err != nil || len(entries) != 1 {
		t.Errorf("prompt.md holds %d entries, %v", len(entries), err)
	}
	// Once prompt.md is gone the same agent runs on the default prompt, which
	// it writes.
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if code, err := a.Run(context.Background()); code != 0 || err != nil {
		t.Fatalf("Run without prompt.md: %d %v", code, err)
	}
	def := "You are a coding agent.\n"
	if static {
		def = assets.PromptLocal
	}
	if raw, err := os.ReadFile(p); err != nil || string(raw) != def {
		t.Errorf("prompt.md written as %q, %v", raw, err)
	}
	reqs := e.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests without prompt.md", len(reqs))
	}
	if sys := messages(t, reqs[0])[0].Get("content").String(); !strings.HasPrefix(sys, strings.TrimRight(def, "\n")) {
		t.Errorf("system prompt %q", sys)
	}
}

func TestUnreadablePromptStopsStart(t *testing.T) { testUnreadablePromptDirectory(t, false) }

func TestUnreadablePromptStopsStartStaticProfile(t *testing.T) {
	testUnreadablePromptDirectory(t, true)
}
