package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// helperEnv makes the test binary act as a child program (see TestProcHelperChild).
const helperEnv = "FREEHAND_PROC_HELPER"

// TestProcHelperChild is the child program the tests below start: it does what
// FREEHAND_PROC_HELPER says and exits.
func TestProcHelperChild(t *testing.T) {
	switch os.Getenv(helperEnv) {
	case "":
		return
	case "exit3":
		fmt.Println("bye")
		os.Exit(3)
	case "print":
		fmt.Println(strings.Repeat("x", 64))
		os.Exit(0)
	case "sleep":
		fmt.Println("started")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(9)
}

func child(mode string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcHelperChild$")
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	return cmd
}

func TestKindNamesLabelsAndFamilies(t *testing.T) {
	for _, c := range []struct {
		k            Kind
		name, label  string
		isPowerShell bool
	}{
		{KindPOSIX, "bash", "bash", false},
		{KindGitBash, "bash", "Git Bash", false},
		{KindWSL, "bash", "WSL bash", false},
		{KindPwsh, "pwsh", "PowerShell 7", true},
		{KindPowerShell, "powershell", "Windows PowerShell 5.1", true},
		{Kind(42), "bash", "bash", false},
	} {
		if c.k.Name() != c.name || c.k.Label() != c.label || c.k.IsPowerShell() != c.isPowerShell {
			t.Errorf("kind %d: %q %q %v", c.k, c.k.Name(), c.k.Label(), c.k.IsPowerShell())
		}
	}
}

func TestArgvOfBashKinds(t *testing.T) {
	if got := (Shell{Kind: KindWSL, Path: "wsl.exe"}).Argv("-lc", "echo hi"); strings.Join(got, "|") != "wsl.exe|-e|bash|-lc|echo hi" {
		t.Fatalf("WSL argv %q", got)
	}
	for _, k := range []Kind{KindPOSIX, KindGitBash} {
		if got := (Shell{Kind: k, Path: "/bin/bash"}).Argv("-c", "x"); strings.Join(got, "|") != "/bin/bash|-c|x" {
			t.Fatalf("%v argv %q", k, got)
		}
	}
}

func TestWindowsPathsBecomePosixOnlyWhenTheyHaveADrive(t *testing.T) {
	for _, c := range []struct {
		in   string
		wsl  bool
		want string
	}{
		{`c:`, false, `/c`},
		{`C:\`, true, `/mnt/c/`},
		{`C:rel\x`, false, `/c/rel/x`},
		{`Z:/mixed\sep`, true, `/mnt/z/mixed/sep`},
		{`\\server\share\x`, false, `\\server\share\x`},
		{`1:\x`, false, `1:\x`},
		{`C`, false, `C`},
		{``, true, ``},
		{`relative\x`, false, `relative\x`},
	} {
		if got := windowsToPosix(c.in, c.wsl); got != c.want {
			t.Errorf("windowsToPosix(%q, %v) = %q, want %q", c.in, c.wsl, got, c.want)
		}
	}
}

func TestHiddenShellsAreMatchedByNameWhateverTheCaseAndSpaces(t *testing.T) {
	t.Setenv(EnvHideShells, " PWSH , gitbash,")
	for name, want := range map[string]bool{"pwsh": true, "GitBash": true, "wsl": false, "": true, "powershell": false} {
		if got := hidden(name); got != want {
			t.Errorf("hidden(%q) = %v, want %v", name, got, want)
		}
	}
	t.Setenv(EnvHideShells, "pwsh,powershell")
	if _, err := FindPwsh(); !errors.Is(err, ErrNoPwsh) {
		t.Fatalf("hidden pwsh: %v", err)
	}
	if _, err := FindPowerShell(); !errors.Is(err, ErrNoPowerShell) {
		t.Fatalf("hidden powershell: %v", err)
	}
	if _, err := FindShellNamed(" PWSH "); !errors.Is(err, ErrNoPwsh) {
		t.Fatalf("FindShellNamed(pwsh) with pwsh hidden: %v", err)
	}
	if _, err := FindShellNamed("powershell"); !errors.Is(err, ErrNoPowerShell) {
		t.Fatalf("FindShellNamed(powershell) with it hidden: %v", err)
	}
}

func TestFindShellNamedAgreesWithTheFinderItNames(t *testing.T) {
	same := func(name string, a Shell, aerr error, b Shell, berr error) {
		t.Helper()
		if a != b || (aerr == nil) != (berr == nil) {
			t.Fatalf("FindShellNamed(%q) = %+v, %v; want %+v, %v", name, a, aerr, b, berr)
		}
	}
	auto, autoErr := FindAuto()
	for _, n := range []string{"", "auto", " Auto "} {
		s, err := FindShellNamed(n)
		same(n, s, err, auto, autoErr)
	}
	bash, bashErr := FindShell()
	s, err := FindShellNamed("BASH")
	same("BASH", s, err, bash, bashErr)
	if bashErr == nil && auto != bash {
		t.Fatalf("FindAuto = %+v while bash %+v exists", auto, bash)
	}
	if autoErr != nil && !errors.Is(autoErr, ErrNoShell) {
		t.Fatalf("FindAuto error %v", autoErr)
	}
	if _, err := FindShellNamed("zsh"); err == nil || !strings.Contains(err.Error(), `"zsh"`) {
		t.Fatalf("unknown shell: %v", err)
	}
}

func TestStartOfAMissingProgramFailsWithoutAProcess(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-program")
	if p, err := Start(exec.Command(missing)); err == nil || p != nil {
		t.Fatalf("Start = %v, %v", p, err)
	}
	code, killed, err := Run(context.Background(), exec.Command(missing))
	if err == nil || code != -1 || killed {
		t.Fatalf("Run = %d, %v, %v", code, killed, err)
	}
}

func TestExitCodeOfAChildAndKillAfterWaitIsANoOp(t *testing.T) {
	var out strings.Builder
	cmd := child("exit3")
	cmd.Stdout = &out
	p, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if p.Pid() <= 0 {
		t.Fatalf("pid %d", p.Pid())
	}
	code, killed, err := p.Wait(context.Background())
	if err != nil || killed || code != 3 {
		t.Fatalf("Wait = %d, %v, %v", code, killed, err)
	}
	if strings.TrimSpace(out.String()) != "bye" {
		t.Fatalf("output %q", out.String())
	}
	if err := p.KillTree(); err != nil {
		t.Fatalf("KillTree after Wait: %v", err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("sink refused the output") }

func TestWaitReportsAFailureToCopyOutput(t *testing.T) {
	cmd := child("print")
	cmd.Stdout = failingWriter{}
	code, killed, err := Run(context.Background(), cmd)
	if err == nil || !strings.Contains(err.Error(), "sink refused") || code != -1 || killed {
		t.Fatalf("Run = %d, %v, %v", code, killed, err)
	}
}

func TestACancelledContextKillsTheChild(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd := child("sleep")
	cmd.Stdout = w
	p, err := Start(cmd)
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 7)
	if _, err := r.Read(buf); err != nil {
		_ = p.KillTree()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	code, killed, err := p.Wait(ctx)
	if err != nil || !killed || code == 0 {
		t.Fatalf("Wait = %d, %v, %v", code, killed, err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("kill took %v", d)
	}
	if runtime.GOOS != "windows" && code >= 0 {
		t.Fatalf("a child ended by a signal reports %d", code)
	}
}

func TestResourceCountsOfThisProcess(t *testing.T) {
	rss, err := RSS()
	if err != nil || rss < 1<<20 {
		t.Fatalf("RSS = %d, %v", rss, err)
	}
	before, err := Handles()
	if err != nil || before <= 0 {
		t.Fatalf("Handles = %d, %v", before, err)
	}
	dir := t.TempDir()
	var files []*os.File
	for i := 0; i < 50; i++ {
		f, err := os.Create(filepath.Join(dir, fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	during, err := Handles()
	for _, f := range files {
		f.Close()
	}
	if err != nil || during-before < 40 {
		t.Fatalf("Handles with 50 more files open: %d → %d (%v)", before, during, err)
	}
}
