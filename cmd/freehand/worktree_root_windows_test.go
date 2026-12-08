//go:build windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/sandbox"
	"github.com/tidwall/gjson"
)

// commandEngine is a fake chat engine: the first request of each agent gets
// one bash call of command, the next (with its result) the answer "done".
type commandEngine struct {
	command string
	mu      sync.Mutex
	bodies  [][]byte
}

func (c *commandEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.bodies = append(c.bodies, body)
	c.mu.Unlock()
	answered := strings.Contains(string(body), `"role":"tool"`) || strings.Contains(string(body), `"role": "tool"`)
	args, _ := json.Marshal(map[string]string{"command": c.command, "description": "Make a file"})
	call, _ := json.Marshal([]map[string]any{{"index": 0, "id": "c1", "type": "function",
		"function": map[string]any{"name": "bash", "arguments": string(args)}}})
	if gjson.GetBytes(body, "stream").Bool() {
		w.Header().Set("Content-Type", "text/event-stream")
		delta, finish := `{"role": "assistant", "content": "done"}`, "stop"
		if !answered {
			delta, finish = `{"role": "assistant", "tool_calls": `+string(call)+`}`, "tool_calls"
		}
		fmt.Fprintf(w, "data: {\"model\": \"fake\", \"choices\": [{\"index\": 0, \"delta\": %s, \"finish_reason\": null}]}\n\n", delta)
		fmt.Fprintf(w, "data: {\"model\": \"fake\", \"choices\": [{\"index\": 0, \"delta\": {}, \"finish_reason\": %q}], "+
			"\"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 1}}\n\ndata: [DONE]\n\n", finish)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	msg, finish := `{"role": "assistant", "content": "done"}`, "stop"
	if !answered {
		msg, finish = `{"role": "assistant", "content": null, "tool_calls": `+string(call)+`}`, "tool_calls"
	}
	fmt.Fprintf(w, `{"model": "fake", "choices": [{"index": 0, "message": %s, "finish_reason": %q}], `+
		`"usage": {"prompt_tokens": 10, "completion_tokens": 1}}`, msg, finish)
}

// TestSwarmWorktreeRootInDistro (R22): `freehand swarm` with "executor":
// "wsl" and wsl.worktree_root makes each worktree inside the distribution
// (\wsl.localhost\...), the agent's sandbox works in it at /work, and what a
// command writes there is in the worktree the host sees.
func TestSwarmWorktreeRootInDistro(t *testing.T) {
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		t.Skip("wsl.exe not available")
	}
	if os.Getenv(sandbox.HostBinaryEnv) == "" {
		bin := filepath.Join(t.TempDir(), sandbox.HostBinaryName)
		cmd := exec.Command("go", "build", "-o", bin, "github.com/one-vs/freehand-go/cmd/freehand")
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("building the sandbox host: %v\n%s", err, out)
		}
		t.Setenv(sandbox.HostBinaryEnv, bin)
	}
	eng := &commandEngine{command: "echo made-in-sandbox > made.txt && pwd && ls"}
	srv := httptest.NewServer(eng)
	defer srv.Close()
	t.Setenv(home.EnvHome, t.TempDir())
	t.Setenv("FH_TEST_KEY", "sk-test-not-real")
	linuxRoot := fmt.Sprintf("~/.freehand/worktrees-test-%d", time.Now().UnixNano())
	hostRoot, _, err := sandbox.WorktreeRoot(context.Background(), "", linuxRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(hostRoot) }()
	settings, _ := json.Marshal(map[string]any{"executor": "wsl", "wsl": map[string]any{"network": "none", "worktree_root": linuxRoot}})
	if err := os.MkdirAll(filepath.Dir(config.SettingsPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.SettingsPath(), settings, 0o644); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "config", "user.email", "t@example.invalid")
	gitIn(t, repo, "config", "user.name", "t")
	for name, body := range map[string]string{"README.md": "x\n", "plan.md": "Plan.\n", "tasks.md": "## Alpha\nDo alpha.\n\n## Beta\nDo beta.\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "init")
	defer gitIn(t, repo, "worktree", "prune")

	start := time.Now()
	rc, out, errs := runApp(t, repo, "--provider", "openai-chat", "--api-base", srv.URL+"/v1", "--model", "fake",
		"--api-key-env", "FH_TEST_KEY", "swarm", "--plan", "plan.md", "--tasks", "tasks.md")
	if rc != 0 {
		t.Fatalf("rc=%d\nout:\n%s\nerr:\n%s", rc, out, errs)
	}
	t.Logf("swarm of 2 in the distribution: %v", time.Since(start).Round(time.Millisecond))
	var dirs []string
	for _, l := range strings.Split(out, "\n") {
		if d, ok := strings.CutPrefix(strings.TrimSpace(l), "worktree "); ok {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) != 2 {
		t.Fatalf("report:\n%s", out)
	}
	for _, d := range dirs {
		if !strings.HasPrefix(strings.ToLower(d), strings.ToLower(filepath.Join(hostRoot, "proj-swarm"))+`\`) {
			t.Fatalf("worktree %s is not under %s", d, hostRoot)
		}
		b, err := os.ReadFile(filepath.Join(d, "made.txt"))
		if err != nil || strings.TrimSpace(string(b)) != "made-in-sandbox" {
			t.Fatalf("%s: made.txt %q %v", d, b, err)
		}
		if _, err := os.Stat(filepath.Join(d, "README.md")); err != nil {
			t.Fatalf("%s: not a checkout: %v", d, err)
		}
	}
	if len(eng.bodies) != 4 {
		t.Fatalf("%d requests", len(eng.bodies))
	}
	for _, b := range eng.bodies {
		if !strings.Contains(string(b), `"role":"tool"`) && !strings.Contains(string(b), `"role": "tool"`) {
			continue
		}
		if !strings.Contains(string(b), "/work") || !strings.Contains(string(b), "README.md") {
			t.Fatalf("the command did not run in the worktree at /work: %s", b)
		}
	}
	if br := gitIn(t, repo, "branch", "--list", "swarm/*"); len(strings.Split(br, "\n")) != 2 {
		t.Fatalf("branches:\n%s", br)
	}
	if st := gitIn(t, repo, "status", "--porcelain"); st != "" {
		t.Errorf("repository changed:\n%s", st)
	}
}
