//go:build windows

package proc

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func needPowerShell(t *testing.T) Shell {
	t.Helper()
	sh, err := FindPowerShell()
	if err != nil {
		t.Skip(err)
	}
	return sh
}

func runPowerShell(t *testing.T, ctx context.Context, sh Shell, script string) (string, int, bool) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	argv := sh.Argv("-c", script)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = f, f
	code, killed, err := Run(ctx, cmd)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	return strings.ReplaceAll(string(b), "\r\n", "\n"), code, killed
}

func TestPowerShellFound(t *testing.T) {
	sh := needPowerShell(t)
	if !strings.EqualFold(filepath.Base(sh.Path), "powershell.exe") || !filepath.IsAbs(sh.Path) {
		t.Fatal(sh.Path)
	}
	if s, err := FindShellNamed("powershell"); err != nil || s.Kind != KindPowerShell {
		t.Fatal(s, err)
	}
	t.Setenv(EnvHideShells, "powershell")
	if _, err := FindPowerShell(); err == nil {
		t.Fatal("hidden shell found")
	}
}

// TestPowerShellUTF8 checks that Cyrillic text written by a script, and by a
// native program it runs, comes out as UTF-8 without a byte order mark.
func TestPowerShellUTF8(t *testing.T) {
	sh := needPowerShell(t)
	text, code, _ := runPowerShell(t, context.Background(), sh,
		`Write-Output "привет мир"; cmd /c echo ok; [Console]::Error.WriteLine("ошибка"); exit 3`)
	if code != 3 {
		t.Fatalf("exit %d: %q", code, text)
	}
	if !strings.HasPrefix(text, "привет мир\n") || !strings.Contains(text, "ok\n") || !strings.Contains(text, "ошибка\n") {
		t.Fatalf("text %q", text)
	}
}

// TestKillTreePowerShell: a timed-out Windows PowerShell command and the
// processes it started are gone 2 s after the kill.
func TestKillTreePowerShell(t *testing.T) {
	sh := needPowerShell(t)
	child := `$c = Start-Process -FilePath powershell.exe -ArgumentList '-NoProfile','-NonInteractive','-Command','Start-Sleep 1000' -PassThru -NoNewWindow; "pid $($c.Id)"; `
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	text, _, killed := runPowerShell(t, ctx, sh, child+child+"Start-Sleep 1000")
	diagStart := time.Now() // the kill is done
	if !killed {
		t.Fatalf("not killed: %q", text)
	}
	var pids []int
	for _, m := range regexp.MustCompile(`pid (\d+)`).FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[1])
		pids = append(pids, n)
	}
	if len(pids) != 2 {
		t.Fatalf("pids not printed: %q", text)
	}
	time.Sleep(2 * time.Second)
	for _, p := range pids {
		if alive(p) {
			t.Errorf("descendant %d still alive: %s", p, diagPid(p, diagStart))
		}
	}
}

func TestFindAutoOrder(t *testing.T) {
	t.Setenv(EnvHideShells, "gitbash,wsl,pwsh")
	s, err := findShell()
	if err == nil {
		t.Fatalf("bash found while hidden: %v", s)
	}
	if _, err := FindPowerShell(); err != nil {
		t.Skip(err)
	}
	// FindAuto uses the cached FindShell; check the fallback chain directly.
	if _, err := FindPwsh(); err == nil {
		t.Fatal("pwsh found while hidden")
	}
}
