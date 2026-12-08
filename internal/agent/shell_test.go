package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/tidwall/gjson"
)

func toolDescription(t *testing.T, a *Agent) string {
	t.Helper()
	return gjson.GetBytes(a.tools()[0], "description").String()
}

func startAgent(t *testing.T, dir string, sh *proc.Shell) *Agent {
	t.Helper()
	a, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	a.User, a.Shell = "u", sh
	if _, err := a.Start(); err != nil {
		t.Fatal(err)
	}
	return a
}

// The description names the shell kind and version; bash kinds share one text.
func TestShellDescriptions(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	for _, c := range []struct {
		kind proc.Kind
		want string
	}{
		{proc.KindGitBash, "Run a bash command"},
		{proc.KindWSL, "Run a bash command"},
		{proc.KindPwsh, "PowerShell 7"},
		{proc.KindPowerShell, "Windows PowerShell 5.1"},
	} {
		a := startAgent(t, filepath.Join(tmp, c.kind.Name()+c.kind.Label()), &proc.Shell{Kind: c.kind, Path: "x"})
		if d := toolDescription(t, a); !strings.Contains(d, c.want) {
			t.Errorf("%v: %s", c.kind, d)
		}
		if gjson.GetBytes(a.tools()[0], "name").String() != "bash" {
			t.Error("tool name changed")
		}
		if _, ok := a.meta.vals["shell"]; ok {
			t.Error("explicit shell recorded in meta")
		}
	}
}

// A shell recorded by an earlier run of the session wins over a fresh "auto"
// search, so a resumed session keeps its tool description.
func TestShellAutoResumeStable(t *testing.T) {
	if _, err := proc.FindPowerShell(); err != nil {
		t.Skip(err)
	}
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	dir := filepath.Join(tmp, "s")
	a := startAgent(t, dir, nil)
	if err := os.WriteFile(a.session.Meta(), []byte(`{"turn": 1, "shell": "powershell"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	b := startAgent(t, dir, nil)
	if d := toolDescription(t, b); !strings.Contains(d, "Windows PowerShell 5.1") {
		t.Fatalf("resumed description: %s", d)
	}
	if sh, _ := b.shell(); sh == nil || sh.Kind != proc.KindPowerShell {
		t.Fatalf("resumed shell %v", sh)
	}
}

// With a bash found, "auto" keeps the bash description and meta.json unchanged.
func TestShellAutoBash(t *testing.T) {
	sh, err := proc.FindShell()
	if err != nil {
		t.Skip(err)
	}
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	a := startAgent(t, filepath.Join(tmp, "s"), nil)
	if got, _ := a.shell(); got == nil || *got != sh {
		t.Fatalf("auto picked %v, want %v", got, sh)
	}
	if string(a.tools()[0]) != string(ToolSpecs("u")[0]) {
		t.Error("bash description changed")
	}
	if _, ok := a.meta.vals["shell"]; ok {
		t.Error("bash recorded in meta")
	}
}
