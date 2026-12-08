package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/one-vs/freehand-go/internal/snapshots"
)

// cleanEnv is the environment of a Windows machine with only what ships with
// Windows: PATH is the system directory and Windows PowerShell, and the
// shells that are installed here are hidden from the search.
func cleanEnv(t *testing.T, homeDir string) []string {
	sys := os.Getenv("SystemRoot")
	if sys == "" {
		t.Skip("SystemRoot is not set")
	}
	s32 := filepath.Join(sys, "System32")
	env := []string{
		"PATH=" + s32 + ";" + filepath.Join(s32, "WindowsPowerShell", "v1.0"),
		"SystemRoot=" + sys, "SystemDrive=" + os.Getenv("SystemDrive"), "windir=" + sys,
		"TEMP=" + os.TempDir(), "TMP=" + os.TempDir(),
		"USERPROFILE=" + homeDir, "LOCALAPPDATA=" + filepath.Join(homeDir, "AppData", "Local"),
		"APPDATA=" + filepath.Join(homeDir, "AppData", "Roaming"),
		home.EnvHome + "=" + filepath.Join(homeDir, ".freehand"),
		"OPENAI_API_KEY=sk-test-not-real",
		proc.EnvHideShells + "=gitbash,wsl,pwsh",
	}
	return env
}

// TestCleanWindows is acceptance check A17: on Windows without git, Git Bash,
// WSL or PowerShell 7, `freehand -p` runs the model's command in Windows
// PowerShell 5.1, and `doctor` names what is missing.
func TestCleanWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	if _, err := proc.FindPowerShell(); err != nil {
		t.Skip(err)
	}
	bin := filepath.Join(t.TempDir(), "freehand.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	homeDir, cwd := t.TempDir(), t.TempDir()
	env := cleanEnv(t, homeDir)
	run := func(stdin string, argv ...string) (int, string) {
		t.Helper()
		cmd := exec.Command(bin, argv...)
		cmd.Env, cmd.Dir = env, cwd
		cmd.Stdin = strings.NewReader(stdin)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		return cmd.ProcessState.ExitCode(), out.String()
	}

	rc, out := run("", "doctor")
	if rc != 0 {
		t.Errorf("doctor rc=%d:\n%s", rc, out)
	}
	for _, want := range []string{"! git", "! bash (Git Bash)", "! WSL", "! pwsh", "✓ powershell",
		"Windows PowerShell 5.1; \"shell\": \"auto\""} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q:\n%s", want, out)
		}
	}

	srv := golden.NewServer(t,
		sseBash(`Set-Content -Path hello.txt -Value 'привет' -Encoding UTF8; if ($?) { Write-Output "made $PSVersionTable.PSVersion.Major" }`),
		sseText("created hello.txt"))
	rc, out = run("", "--api-base", srv.URL+"/v1", "-p", "create hello.txt")
	if rc != 0 || !strings.Contains(out, "created hello.txt") {
		t.Fatalf("rc=%d:\n%s", rc, out)
	}
	b, err := os.ReadFile(filepath.Join(cwd, "hello.txt"))
	if err != nil {
		t.Fatalf("hello.txt not created: %v\n%s", err, out)
	}
	if !strings.Contains(string(b), "привет") {
		t.Errorf("hello.txt = %q", b)
	}
	got := srv.Received()
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	if !strings.Contains(string(got[0].Body), "Windows PowerShell 5.1") {
		t.Errorf("tool description does not name the shell: %s", got[0].Body)
	}
	if !strings.Contains(string(got[1].Body), "made") {
		t.Errorf("command output not sent back: %s", got[1].Body)
	}

	srv2 := golden.NewServer(t)
	rc, out = run("/undo\n", "--api-base", srv2.URL+"/v1")
	if rc != 0 || !strings.Contains(out, snapshots.NoGit) {
		t.Errorf("REPL without git: rc=%d\n%s", rc, out)
	}
}
