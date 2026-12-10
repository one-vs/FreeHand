package proc

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testShell(t *testing.T) Shell {
	t.Helper()
	sh, err := FindShell()
	if err != nil {
		t.Skip(err)
	}
	if sh.Kind == KindWSL {
		t.Skip("WSL pids are not host pids")
	}
	return sh
}

// bgPid prints the host pid of the last background job.
func bgPid(sh Shell) string {
	if sh.Kind == KindGitBash {
		return `cat /proc/$!/winpid`
	}
	return `echo $!`
}

func readPids(t *testing.T, path string, n int) []int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var pids []int
		if f, err := os.Open(path); err == nil {
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if v, err := strconv.Atoi(strings.TrimSpace(sc.Text())); err == nil {
					pids = append(pids, v)
				}
			}
			f.Close()
		}
		if len(pids) >= n {
			return pids
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("pids not printed to %s", path)
	return nil
}

// survivors waits up to 2 s for the descendants pids, started before killAt,
// to die and returns those still alive. A survivor is killed so it does not
// outlive the test.
func survivors(pids []int, killAt time.Time) []int {
	deadline := time.Now().Add(2 * time.Second)
	for {
		var left []int
		for _, p := range pids {
			if descendantAlive(p, killAt) {
				left = append(left, p)
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			for _, p := range left {
				killPid(p)
			}
			return left
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestKillTree(t *testing.T) {
	sh := testShell(t)
	out := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	script := "sleep 1000 & " + bgPid(sh) + "; sleep 1000 & " + bgPid(sh) + "; sleep 1000"
	argv := sh.Argv("-c", script)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = f, f
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	killAt, _ := ctx.Deadline()
	p, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	pids := readPids(t, out, 2)
	pids = append(pids, p.Pid())
	start := time.Now()
	_, killed, err := p.Wait(ctx)
	if err != nil || !killed {
		t.Fatalf("killed=%v err=%v", killed, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("wait took %v", d)
	}
	for _, pid := range survivors(pids, killAt) {
		t.Errorf("pid %d still alive", pid)
	}
}

func TestBackgroundSurvivesNormalExit(t *testing.T) {
	sh := testShell(t)
	out := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	argv := sh.Argv("-c", "sleep 30 >/dev/null 2>&1 & "+bgPid(sh))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = f
	code, killed, err := Run(context.Background(), cmd)
	if err != nil || killed || code != 0 {
		t.Fatalf("code=%d killed=%v err=%v", code, killed, err)
	}
	pid := readPids(t, out, 1)[0]
	time.Sleep(300 * time.Millisecond)
	if !alive(pid) {
		t.Fatalf("background pid %d died with its parent", pid)
	}
	killPid(pid)
}

func TestExitCode(t *testing.T) {
	sh := testShell(t)
	argv := sh.Argv("-c", "exit 7")
	code, killed, err := Run(context.Background(), exec.Command(argv[0], argv[1:]...))
	if err != nil || killed || code != 7 {
		t.Fatalf("code=%d killed=%v err=%v", code, killed, err)
	}
}

func TestHostPath(t *testing.T) {
	cases := []struct {
		kind     Kind
		in, want string
	}{
		{KindPOSIX, `C:\x`, `C:\x`},
		{KindGitBash, `C:\Users\a b\s`, `/c/Users/a b/s`},
		{KindGitBash, `D:`, `/d`},
		{KindWSL, `C:\x\y`, `/mnt/c/x/y`},
		{KindGitBash, `/already/posix`, `/already/posix`},
	}
	for _, c := range cases {
		if got := (Shell{Kind: c.kind}).HostPath(c.in); got != c.want {
			t.Errorf("%v %q: got %q want %q", c.kind, c.in, got, c.want)
		}
	}
}

func TestPwshArgv(t *testing.T) {
	sh := Shell{Kind: KindPwsh, Path: "pwsh"}
	a := sh.Argv("-lc", "exit 3")
	if len(a) != 5 || a[1] != "-NoProfile" || a[2] != "-NonInteractive" || a[3] != "-Command" ||
		!strings.Contains(a[4], "[Console]::OutputEncoding=[System.Text.Encoding]::UTF8") || !strings.HasSuffix(a[4], "\nexit 3") {
		t.Fatal(a)
	}
	if sh.HostPath(`C:\x`) != `C:\x` {
		t.Fatal("pwsh paths are native")
	}
	if _, err := FindShellNamed("fish"); err == nil {
		t.Fatal("unknown shell accepted")
	}
	if s, err := FindShellNamed("pwsh"); err == nil && s.Kind != KindPwsh {
		t.Fatal(s)
	}
}

func TestPowerShellArgv(t *testing.T) {
	sh := Shell{Kind: KindPowerShell, Path: `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`}
	a := sh.Argv("-lc", "exit 3")
	want := []string{sh.Path, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command"}
	if len(a) != 7 || strings.Join(a[:6], "|") != strings.Join(want, "|") ||
		!strings.Contains(a[6], "UTF8Encoding $false") || !strings.HasSuffix(a[6], "\nexit 3") {
		t.Fatal(a)
	}
	if sh.HostPath(`C:\x`) != `C:\x` || KindPowerShell.Name() != "powershell" || KindGitBash.Name() != "bash" {
		t.Fatal("powershell kind")
	}
	if runtime.GOOS != "windows" {
		if _, err := FindPowerShell(); err == nil {
			t.Fatal("powershell.exe outside Windows")
		}
	}
}
