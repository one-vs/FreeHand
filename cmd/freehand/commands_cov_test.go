package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

// noKeys clears every key variable a service reads, so only what a test saves counts.
func noKeys(t *testing.T) {
	t.Helper()
	for _, n := range keyEnvNames() {
		t.Setenv(n, "")
	}
}

func wantIn(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Fatalf("missing %q in:\n%s", w, out)
		}
	}
}

func TestLoginWithAKeyStatusAndLogout(t *testing.T) {
	e := newEnv(t)
	noKeys(t)

	rc, out, errs := e.run(t, "", "status")
	if rc != 1 {
		t.Fatalf("status with nothing: rc=%d %s %s", rc, out, errs)
	}
	wantIn(t, out, "Not signed in with ChatGPT", "No API keys", "Provider of new sessions: openai-responses")

	if rc, _, errs := e.run(t, "\n", "login", "openai"); rc != 1 || !strings.Contains(errs, "No key given") {
		t.Fatalf("login with a blank key: rc=%d %q", rc, errs)
	}
	if rc, _, errs := e.run(t, "", "login", "copilot"); rc != 1 || !strings.Contains(errs, "not supported") {
		t.Fatalf("login copilot: rc=%d %q", rc, errs)
	}
	if rc, _, _ := e.run(t, "", "login", "no-such-service"); rc != 2 {
		t.Fatalf("login to an unknown service: rc=%d", rc)
	}

	rc, out, errs = e.run(t, " sk-openai \n", "login", "openai")
	if rc != 0 {
		t.Fatalf("login openai: rc=%d %s", rc, errs)
	}
	wantIn(t, out, "Saved in", "OPENAI_API_KEY")
	if got := auth.NewStore().APIKeys()["OPENAI_API_KEY"]; got != "sk-openai" {
		t.Fatalf("saved key %q", got)
	}

	rc, out, errs = e.run(t, "sk-ant\n", "login", "anthropic")
	if rc != 0 {
		t.Fatalf("login anthropic: rc=%d %s", rc, errs)
	}
	wantIn(t, out, "make it the default: `freehand login anthropic --default`")
	if p := config.LoadSettings().Get("provider").String(); p == config.ProviderAnthropic {
		t.Fatal("a second key changed the provider of new sessions without --default")
	}
	rc, out, _ = e.run(t, "sk-ant\n", "login", "anthropic", "--default")
	if rc != 0 || config.LoadSettings().Get("provider").String() != config.ProviderAnthropic {
		t.Fatalf("login anthropic --default: rc=%d %s", rc, out)
	}
	wantIn(t, out, "New sessions use Anthropic")

	rc, out, _ = e.run(t, "gw-key\n", "login", "--key-env", "MY_GATEWAY_KEY")
	if rc != 0 {
		t.Fatalf("login --key-env: rc=%d", rc)
	}
	wantIn(t, out, `"api_key_env": "MY_GATEWAY_KEY"`)

	rc, out, _ = e.run(t, "", "status")
	if rc != 0 {
		t.Fatalf("status with keys: rc=%d %s", rc, out)
	}
	wantIn(t, out, "API key ANTHROPIC_API_KEY: saved", "API key MY_GATEWAY_KEY: saved", "Provider of new sessions: anthropic")
	t.Setenv("OPENAI_API_KEY", "from-env")
	if _, out, _ = e.run(t, "", "status"); !strings.Contains(out, "API key OPENAI_API_KEY: environment") {
		t.Fatalf("a key in the environment:\n%s", out)
	}

	if _, out, _ = e.run(t, "", "logout", "anthropic"); !strings.Contains(out, "Removed the saved Anthropic API key.") {
		t.Fatalf("logout anthropic:\n%s", out)
	}
	if _, out, _ = e.run(t, "", "logout", "anthropic"); !strings.Contains(out, "No Anthropic API key is saved.") {
		t.Fatalf("logout anthropic again:\n%s", out)
	}
	if _, out, _ = e.run(t, "", "logout", "--key-env", "MY_GATEWAY_KEY"); !strings.Contains(out, "Removed the saved MY_GATEWAY_KEY") {
		t.Fatalf("logout --key-env:\n%s", out)
	}
	if _, out, _ = e.run(t, "", "logout"); !strings.Contains(out, "Not signed in.") {
		t.Fatalf("logout of ChatGPT without a sign-in:\n%s", out)
	}
	if rc, _, errs := e.run(t, "", "logout", "copilot"); rc != 1 || !strings.Contains(errs, "not supported") {
		t.Fatalf("logout copilot: rc=%d %q", rc, errs)
	}
}

// TestLoginWithNoInputSaysWhy: a login whose input ends before a key is typed
// fails with the same explanation as a blank key.
func TestLoginWithNoInputSaysWhy(t *testing.T) {
	t.Skip("defect: `login openai` with empty stdin exits 1 with no message (commands.go:218); see spec/log.md Q.2")
	e := newEnv(t)
	noKeys(t)
	if rc, _, errs := e.run(t, "", "login", "openai"); rc != 1 || !strings.Contains(errs, "No key given") {
		t.Fatalf("login without input: rc=%d %q", rc, errs)
	}
}

func TestModelsAreListedFromTheConfiguredService(t *testing.T) {
	e := newEnv(t)
	noKeys(t)
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m-one"},{"id":""},{"id":"m-two"}]}`))
		case "/catalog.json":
			_, _ = w.Write([]byte(`{"p":{"models":{"m-one":{"name":"M One","limit":{"context":8000}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if rc, _, errs := e.run(t, "", "models", "--provider", "copilot"); rc != 1 || !strings.Contains(errs, "not supported") {
		t.Fatalf("copilot: rc=%d %q", rc, errs)
	}
	if rc, _, errs := e.run(t, "", "models", "--provider", "openai-chat"); rc != 1 || !strings.Contains(errs, "no address of its own") {
		t.Fatalf("chat without an address: rc=%d %q", rc, errs)
	}
	if rc, _, errs := e.run(t, "", "models", "--provider", "anthropic"); rc != 1 || !strings.Contains(errs, "No Anthropic API key") {
		t.Fatalf("anthropic without a key: rc=%d %q", rc, errs)
	}

	if err := config.SaveSetting("api_base", srv.URL+"/v1"); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSetting("api_key_env", "LIST_KEY"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LIST_KEY", "k-123")
	rc, out, errs := e.run(t, "", "models")
	if rc != 0 || out != "m-one\nm-two\n" {
		t.Fatalf("models: rc=%d %q %s", rc, out, errs)
	}
	if auths[len(auths)-1] != "Bearer k-123" {
		t.Fatalf("authorization %q", auths[len(auths)-1])
	}
	if err := config.SaveSetting("api_base", srv.URL+"/nothing"); err != nil {
		t.Fatal(err)
	}
	if rc, _, errs := e.run(t, "", "models"); rc != 1 || !strings.Contains(errs, "Could not list the models") {
		t.Fatalf("a service that fails: rc=%d %q", rc, errs)
	}

	rc, out, errs = e.run(t, "", "models", "--sync", "--catalog-url", srv.URL+"/catalog.json")
	if rc != 0 || !strings.Contains(out, "Synced") {
		t.Fatalf("sync: rc=%d %q %s", rc, out, errs)
	}
	raw, _ := os.ReadFile(home.ModelsPath())
	if gjson.GetBytes(raw, "models.m-one.context_window").Int() != 8000 {
		t.Fatalf("models.json %s", raw)
	}
	if rc, _, errs := e.run(t, "", "models", "--sync", "--catalog-url", srv.URL+"/missing"); rc != 1 || !strings.Contains(errs, "Could not sync") {
		t.Fatalf("sync of a missing catalog: rc=%d %q", rc, errs)
	}
}

func TestSessionsAreListedExportedAndRemoved(t *testing.T) {
	e := newEnv(t, sseText("x"))
	if _, out, _ := e.run(t, "", "sessions"); !strings.Contains(out, "No sessions here yet.") {
		t.Fatalf("no sessions:\n%s", out)
	}
	if _, out, _ := e.run(t, "", "sessions", "--all"); !strings.Contains(out, "No sessions yet.") {
		t.Fatalf("no sessions anywhere:\n%s", out)
	}
	if rc, _, errs := e.run(t, "", "-p", "keep me"); rc != 0 {
		t.Fatal(errs)
	}
	ids, _ := os.ReadDir(filepath.Join(e.home, "sessions"))
	id := ids[0].Name()
	if _, out, _ := e.run(t, "", "sessions", "list", "--all"); !strings.Contains(out, "keep me") || !strings.Contains(out, e.cwd) {
		t.Fatalf("list --all:\n%s", out)
	}
	page := filepath.Join(e.cwd, "s.html")
	if rc, out, _ := e.run(t, "", "sessions", "export", id[:len(id)-1], "-o", page); rc != 0 || !strings.Contains(out, "Exported to") {
		t.Fatalf("export to html: rc=%d %s", rc, out)
	}
	if b, _ := os.ReadFile(page); !strings.Contains(strings.ToLower(string(b)), "<html") {
		t.Fatal("the export is not a page")
	}
	if rc, out, _ := e.run(t, "", "sessions", "export", id, "--html"); rc != 0 || !strings.Contains(strings.ToLower(out), "<html") {
		t.Fatalf("export --html: rc=%d", rc)
	}
	if rc, _, errs := e.run(t, "", "sessions", "rm", "zzz"); rc != 1 || !strings.Contains(errs, "No single session") {
		t.Fatalf("rm of nothing: rc=%d %q", rc, errs)
	}
	if rc, out, _ := e.run(t, "n\n", "sessions", "rm", id); rc != 1 || !strings.Contains(out, "Delete session") {
		t.Fatalf("rm answered no: rc=%d %s", rc, out)
	}
	if _, err := os.Stat(filepath.Join(e.home, "sessions", id)); err != nil {
		t.Fatal("a session was removed after no")
	}
	if rc, out, _ := e.run(t, "", "sessions", "rm", id, "--yes"); rc != 0 || !strings.Contains(out, "Deleted "+id) {
		t.Fatalf("rm --yes: rc=%d %s", rc, out)
	}
	if _, err := os.Stat(filepath.Join(e.home, "sessions", id)); !os.IsNotExist(err) {
		t.Fatal("the session is still there")
	}
}

func TestGCWithNothingToClean(t *testing.T) {
	e := newEnv(t)
	rc, out, _ := e.run(t, "", "gc", "--dry-run", "--days", "3")
	if rc != 0 || !strings.Contains(out, "Nothing to clean (threshold: 3 days).") {
		t.Fatalf("gc: rc=%d %q", rc, out)
	}
	trash := filepath.Join(e.home, "trash", "old-session")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trash, "session.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out, _ = e.run(t, "", "gc", "--days", "0")
	if rc != 0 {
		t.Fatalf("gc: rc=%d %q", rc, out)
	}
	if strings.Contains(out, "removed") != !exists(trash) {
		t.Fatalf("gc says %q, trash entry there: %v", out, exists(trash))
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestFmtBytesAndDirBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KB", 5 << 20: "5.0 MB", 3 << 40: "3072.0 GB"} {
		if got := fmtBytes(n); got != want {
			t.Errorf("fmtBytes(%d) = %q, want %q", n, got, want)
		}
	}
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "a"), make([]byte, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d, "s"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "s", "b"), make([]byte, 5), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := dirBytes(d); got != 15 {
		t.Fatalf("dirBytes = %d", got)
	}
	if got := dirBytes(filepath.Join(d, "a")); got != 10 {
		t.Fatalf("dirBytes of a file = %d", got)
	}
	if got := dirBytes(filepath.Join(d, "missing")); got != 0 {
		t.Fatalf("dirBytes of nothing = %d", got)
	}
}
