package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

const typoSettings = `{"modle": "x", "vg": {"rnu": ["w"]}, "mcp_servers": {"s": {"command": "c", "own_field": 1}}}`

var typoWarnings = []string{
	`unknown key "modle" (did you mean "model"?)`,
	`unknown key "vg.rnu" (did you mean "vg.run"?)`,
}

func writeSettings(t *testing.T, raw string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// An unknown key of config.json is warned of once on stderr when a command
// starts, never on stdout; doctor lists it in its report instead; the
// fields of open objects (an MCP server's) are not reported.
func TestKnownKeysWarnAtStart(t *testing.T) {
	t.Setenv(home.EnvHome, writeSettings(t, typoSettings))
	rc, out, errOut := runApp(t, t.TempDir(), "gc", "--dry-run")
	if rc != 0 {
		t.Fatalf("gc rc=%d\n%s\n%s", rc, out, errOut)
	}
	if strings.Contains(out, "unknown key") {
		t.Fatalf("warning on stdout: %q", out)
	}
	for _, w := range typoWarnings {
		if strings.Count(errOut, w) != 1 {
			t.Errorf("stderr has %q %d times:\n%s", w, strings.Count(errOut, w), errOut)
		}
	}
	if strings.Count(errOut, "unknown key") != len(typoWarnings) || !strings.Contains(errOut, "config.json: ") {
		t.Errorf("stderr:\n%s", errOut)
	}

	_, out, errOut = runApp(t, t.TempDir(), "doctor")
	if strings.Contains(errOut, "unknown key") {
		t.Errorf("doctor warned on stderr too:\n%s", errOut)
	}
	for _, w := range typoWarnings {
		if !strings.Contains(out, "! config keys") || strings.Count(out, w) != 1 {
			t.Errorf("doctor report lacks %q:\n%s", w, out)
		}
	}

	t.Setenv(home.EnvHome, writeSettings(t, `{"model": "m", "vg": {"run": "w"}}`))
	_, out, errOut = runApp(t, t.TempDir(), "gc", "--dry-run")
	if strings.Contains(errOut+out, "unknown key") {
		t.Fatalf("known keys warned of:\n%s\n%s", out, errOut)
	}
	_, out, _ = runApp(t, t.TempDir(), "doctor")
	if !strings.Contains(out, "✓ config keys") || !strings.Contains(out, "all known") {
		t.Fatalf("doctor:\n%s", out)
	}
}

// The web server warns on stderr when it starts; its stdout stays the
// address line.
func TestKnownKeysWarnWebStart(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the program")
	}
	bin := webBinary(t)
	cmd := exec.Command(bin, "web", "--json")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), home.EnvHome+"="+writeSettings(t, typoSettings))
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	n, _ := out.Read(buf)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	got := map[string]any{}
	if err := json.Unmarshal(bytes.TrimSpace(buf[:n]), &got); err != nil || got["url"] == nil {
		t.Fatalf("stdout is not the address line: %q", buf[:n])
	}
	for _, w := range typoWarnings {
		if strings.Count(errb.String(), w) != 1 {
			t.Errorf("web stderr has %q %d times:\n%s", w, strings.Count(errb.String(), w), errb.String())
		}
	}
}
