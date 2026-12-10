package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/provider/golden"
)

// fakeProvider is an OpenAI Responses service: a model list, then replies in
// order to each request.
type fakeProvider struct {
	mu      sync.Mutex
	replies []golden.Reply
	posts   []string
}

func (f *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		_, _ = w.Write([]byte(`{"data": [{"id": "fake-model"}, {"id": "other-model"}]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.posts = append(f.posts, r.URL.Path)
		if len(f.replies) == 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		next := f.replies[0]
		f.replies = f.replies[1:]
		next.Write(w)
	default:
		http.NotFound(w, r)
	}
}

// checkEnv is a temporary home with a fake provider and its API key.
func checkEnv(t *testing.T, replies ...golden.Reply) (*fakeProvider, string) {
	t.Helper()
	f := &fakeProvider{replies: replies}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv(home.EnvHome, t.TempDir())
	t.Setenv("OPENAI_API_KEY", "sk-test-not-real")
	t.Setenv("ANTHROPIC_API_KEY", "")
	return f, srv.URL + "/v1"
}

func runCheck(t *testing.T, argv ...string) (int, string, string) {
	t.Helper()
	var out, errb strings.Builder
	a := &app{stdin: strings.NewReader(""), stdout: &out, stderr: &errb, cwd: t.TempDir()}
	rc := a.main(append([]string{"check"}, argv...))
	return rc, out.String(), errb.String()
}

func checkTemps(t *testing.T) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(os.TempDir(), "freehand-check-*"))
	return m
}

func TestCheckCommandRunsATinyAgentAgainstTheProvider(t *testing.T) {
	f, base := checkEnv(t, sseBash("echo freehand-check && cat check_token.txt"), sseText("freehand-check\nok"))
	before := len(checkTemps(t))
	rc, out, errs := runCheck(t, "--api-base", base, "--model", "fake-model")
	if rc != 0 {
		t.Fatalf("rc=%d out=%s err=%s", rc, out, errs)
	}
	for _, want := range []string{"check: openai-responses at " + base, "✓ 2 models listed (sample: fake-model, other-model)",
		"model for the run: fake-model (reasoning effort low)", "✓ agent run: status done after 2 model calls",
		"✓ streaming: 2 completed responses", "✓ function tool call (bash) accepted and executed",
		"✓ multi-turn tool + status round trip accepted (2 model calls)", "tokens: input 20 (cached 0), output 4",
		"All checks passed."} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "✗") || len(f.posts) != 2 {
		t.Fatalf("posts %d, out:\n%s", len(f.posts), out)
	}
	if ents, _ := os.ReadDir(filepath.Join(os.Getenv(home.EnvHome), "sessions")); len(ents) != 0 {
		t.Fatalf("the check left sessions: %v", ents)
	}
	if after := len(checkTemps(t)); after != before {
		t.Fatalf("the check left its temporary folder (%d → %d)", before, after)
	}
}

func TestCheckCommandReportsAFailedRun(t *testing.T) {
	// The model answers without calling bash: one model call, no tool output.
	_, base := checkEnv(t, sseText("I will not run anything."))
	rc, out, _ := runCheck(t, "--api-base", base, "--model", "fake-model")
	if rc != 1 || !strings.Contains(out, "✗ function tool call (bash) accepted and executed") ||
		!strings.Contains(out, "✗ multi-turn tool + status round trip accepted (1 model calls)") ||
		!strings.Contains(out, "Some checks failed.") {
		t.Fatalf("rc=%d out:\n%s", rc, out)
	}
}

func TestCheckCommandNeedsCredentials(t *testing.T) {
	f, _ := checkEnv(t)
	rc, out, errs := runCheck(t, "anthropic")
	if rc != 1 || !strings.Contains(errs, "No Anthropic API key") || out != "" || len(f.posts) != 0 {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	if rc, _, errs = runCheck(t, "azure"); rc != 2 || !strings.Contains(errs, "Pass --api-base with the service's address.") {
		t.Fatalf("azure rc=%d err=%q", rc, errs)
	}
}
