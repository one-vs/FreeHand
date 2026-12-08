//go:build unix

package proc

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == GroupCommand {
		os.Exit(Supervise(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// withSupervisor runs f with this test binary as the group supervisor.
func withSupervisor(t *testing.T, f func()) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	Supervisor = exe
	defer func() { Supervisor = "" }()
	f()
}

// TestSupervisorPassesExitCodesAndOutput: under the supervisor a command's
// output and exit status are what they are without it, and killing the group
// kills the command too.
func TestSupervisorPassesExitCodesAndOutput(t *testing.T) {
	withSupervisor(t, func() {
		cmd := exec.Command("sh", "-c", "echo hello; exit 3")
		pr, pw, _ := os.Pipe()
		cmd.Stdout = pw
		code, killed, err := Run(context.Background(), cmd)
		pw.Close()
		b := make([]byte, 64)
		n, _ := pr.Read(b)
		pr.Close()
		if err != nil || killed || code != 3 || string(b[:n]) != "hello\n" {
			t.Fatalf("code=%d killed=%v err=%v out=%q", code, killed, err, b[:n])
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		t0 := time.Now()
		code, killed, err = Run(ctx, exec.Command("sh", "-c", "sleep 30"))
		if err != nil || !killed || code != -9 || time.Since(t0) > 5*time.Second {
			t.Fatalf("killed run: code=%d killed=%v err=%v after %v", code, killed, err, time.Since(t0))
		}
	})
}

// TestKillTreeUnderSupervisor is TestKillTree with the supervisor leading the group.
func TestKillTreeUnderSupervisor(t *testing.T) {
	withSupervisor(t, func() { TestKillTree(t) })
}
