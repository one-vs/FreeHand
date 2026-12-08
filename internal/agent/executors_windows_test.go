//go:build windows

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/sandbox"
	"github.com/tidwall/gjson"
)

var elapsed = regexp.MustCompile(`-?[0-9.]+ min elapsed`)

// A20: one scenario (create a file, build, read the build output) runs on
// the host and in the WSL sandbox; the transcripts are the same up to the
// command outputs.
func TestExecutors(t *testing.T) {
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		t.Skip("wsl.exe not available")
	}
	if _, err := proc.FindShellNamed("bash"); err != nil {
		t.Skip("no bash on the host:", err)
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
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	steps := []string{
		`printf 'echo built ok\n' > build.sh`,
		`sh build.sh > build.log 2>&1`,
		`cat build.log`,
	}
	runOne := func(name string, extra map[string]any) []byte {
		e := &engine{}
		e.script = func(n int, _ []byte) (int, string) {
			if n < len(steps) {
				return 200, chatToolCall(fmt.Sprintf("call_%d", n), steps[n], 100+n)
			}
			return 200, chatReply("done", 200)
		}
		a, _, stop := localSession(t, tmp, name, e, extra)
		defer stop()
		defer a.Close()
		status, reply, err := a.Submit(context.Background(), "build it", nil)
		if err != nil || status != StatusReplied || reply != "done" {
			t.Fatalf("%s: %q %q %v", name, status, reply, err)
		}
		reqs := e.requests()
		if len(reqs) != len(steps)+1 {
			t.Fatalf("%s: %d requests", name, len(reqs))
		}
		last := reqs[len(reqs)-1]
		if desc := gjson.GetBytes(last, "tools.0.function.description").String(); name == "wsl" && !strings.Contains(desc, "/work") {
			t.Errorf("wsl tool description: %s", desc)
		}
		if b, err := os.ReadFile(filepath.Join(tmp, name+"-work", "build.log")); err != nil || string(b) != "built ok\n" {
			t.Errorf("%s: build.log on the host: %q %v", name, b, err)
		}
		return last
	}
	local := runOne("local", map[string]any{"executor": "local", "shell": "bash"})
	wsl := runOne("wsl", map[string]any{"executor": "wsl", "wsl": map[string]any{"network": "none"}})

	mask := func(body []byte) []string {
		var out []string
		for _, m := range messages(t, body) {
			if m.Get("role").String() == "tool" {
				out = append(out, `{"role":"tool","tool_call_id":`+m.Get("tool_call_id").Raw+`}`)
				continue
			}
			// Elapsed time in the harness status lines differs between runs.
			out = append(out, elapsed.ReplaceAllString(m.Raw, "N min elapsed"))
		}
		return out
	}
	lm, wm := mask(local), mask(wsl)
	if len(lm) != len(wm) {
		t.Fatalf("%d messages on the host, %d in wsl", len(lm), len(wm))
	}
	for i := range lm {
		if lm[i] != wm[i] {
			t.Errorf("message %d differs:\nlocal %s\nwsl   %s", i, lm[i], wm[i])
		}
	}
	for name, body := range map[string][]byte{"local": local, "wsl": wsl} {
		var read gjson.Result
		for _, m := range messages(t, body) {
			if m.Get("role").String() == "tool" {
				read = m
			}
		}
		if !strings.Contains(read.Get("content").String(), "built ok") {
			raw, _ := json.Marshal(read.Value())
			t.Errorf("%s: last tool output %s", name, raw)
		}
	}
}
