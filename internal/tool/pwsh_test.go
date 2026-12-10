package tool

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/proc"
)

func needPwsh(t *testing.T) proc.Shell {
	t.Helper()
	sh, err := proc.FindPwsh()
	if err != nil {
		t.Skip(err)
	}
	return sh
}

func TestBashPwsh(t *testing.T) {
	needPwsh(t)
	req := request(t, `Write-Output "привет мир"; [Console]::Error.WriteLine("err"); Write-Output $env:FREEHAND_SESSION; exit 3`)
	req.ShellName = "pwsh"
	r, err := Bash(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Ran || r.ExitCode != 3 {
		t.Fatalf("%+v", r)
	}
	text := strings.ReplaceAll(r.Text, "\r\n", "\n")
	if !strings.HasPrefix(text, "привет мир\n") || !strings.Contains(text, "err\n") ||
		!strings.Contains(text, req.SessionDir+"\n") || !exitTail.MatchString(text) {
		t.Fatalf("text %q", r.Text)
	}
}

func TestBashUnknownShell(t *testing.T) {
	req := request(t, `echo hi`)
	req.ShellName = "fish"
	r, err := Bash(context.Background(), req)
	if err != nil || r.Ran || !strings.Contains(r.Text, `unknown shell "fish"`) {
		t.Fatalf("%+v %v", r, err)
	}
}

// TestKillTreePwsh is acceptance check A5 for pwsh: a timed-out command and
// the processes it started are gone 2 s after the kill.
func TestKillTreePwsh(t *testing.T) {
	needPwsh(t)
	child := `$c = Start-Process -FilePath ([Environment]::ProcessPath) -ArgumentList '-NoProfile','-NonInteractive','-Command','Start-Sleep 1000' -PassThru -NoNewWindow; "pid $($c.Id)"; `
	req := request(t, child+child+"Start-Sleep 1000")
	req.ShellName = "pwsh"
	req.Timeout = float64(5)
	r, err := Bash(context.Background(), req)
	diagStart := time.Now() // the kill is done
	if err != nil {
		t.Fatal(err)
	}
	if !r.Killed || !strings.HasSuffix(r.Text, "\n[killed after 5s timeout]") {
		t.Fatalf("%+v", r)
	}
	var pids []int
	for _, m := range regexp.MustCompile(`pid (\d+)`).FindAllStringSubmatch(r.Text, -1) {
		n, _ := strconv.Atoi(m[1])
		pids = append(pids, n)
	}
	if len(pids) != 2 {
		t.Fatalf("pids not printed: %q", r.Text)
	}
	time.Sleep(2 * time.Second)
	for _, p := range pids {
		if alive(p) {
			t.Errorf("descendant %d still alive: %s", p, diagPid(p, diagStart))
		}
	}
}
