package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/proc"
)

// crashEnv makes the test binary run `freehand` with the arguments in
// crashArgs instead of the tests (see TestCrashChild).
const (
	crashEnv  = "FREEHAND_CRASH_CHILD"
	crashArgs = "FREEHAND_CRASH_ARGS"
	// crashStall makes the child stop halfway through writing transcript.json
	// once it has the given number of items, after creating the file it names
	// in crashStallMark.
	crashStallMark = "FREEHAND_CRASH_STALL_MARK"
)

// TestCrashChild is the process the crash tests kill; it does nothing in a
// normal test run.
func TestCrashChild(t *testing.T) {
	if os.Getenv(crashEnv) == "" {
		t.Skip("run by the crash tests")
	}
	if mark := os.Getenv(crashStallMark); mark != "" {
		home.FaultWriter = func(path string, w io.Writer) io.Writer {
			if filepath.Base(path) != "transcript.json" {
				return w
			}
			return stall{w: w, mark: mark}
		}
	}
	if exe, err := os.Executable(); err == nil && runtime.GOOS != "windows" {
		proc.Supervisor = exe // as main does
	}
	var args []string
	_ = json.Unmarshal([]byte(os.Getenv(crashArgs)), &args)
	cwd, _ := os.Getwd()
	a := &app{stdin: strings.NewReader(""), stdout: os.Stdout, stderr: os.Stderr, cwd: cwd}
	os.Exit(a.main(args))
}

// stall writes half of a transcript, says so, and never returns: the process
// is killed in the middle of the write.
type stall struct {
	w    io.Writer
	mark string
}

func (s stall) Write(p []byte) (int, error) {
	if !strings.Contains(string(p), "stall here") {
		return s.w.Write(p)
	}
	_, _ = s.w.Write(p[:len(p)/2])
	if f, ok := s.w.(*os.File); ok {
		_ = f.Sync()
	}
	_ = os.WriteFile(s.mark, nil, 0o644)
	select {}
}

// startChild runs `freehand args...` as a separate process in cwd.
func startChild(t *testing.T, cwd string, extra []string, args ...string) *exec.Cmd {
	t.Helper()
	raw, _ := json.Marshal(args)
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashChild$", "-test.count=1")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), crashEnv+"=1", crashArgs+"="+string(raw))
	cmd.Env = append(cmd.Env, extra...)
	log, err := os.Create(filepath.Join(t.TempDir(), "child.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

func waitFile(t *testing.T, path string, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			return
		}
		if _, err := os.Stat(path); err == nil && strings.HasSuffix(path, ".mark") {
			return
		}
	}
	t.Fatalf("%s did not appear", path)
}

// onlySession is the one session in the home.
func onlySession(t *testing.T) string {
	t.Helper()
	ents, _ := os.ReadDir(home.SessionsPath())
	if len(ents) != 1 {
		t.Fatalf("%d sessions", len(ents))
	}
	return home.SessionPath(ents[0].Name())
}

func crashHome(t *testing.T, script ...controltest.Step) (*controltest.Engine, string) {
	t.Helper()
	t.Setenv(home.EnvHome, filepath.Join(t.TempDir(), "home"))
	t.Setenv("OPENAI_API_KEY", "")
	e := &controltest.Engine{Script: script}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e, t.TempDir()
}

// checkResumes checks that transcript.json is valid JSON and that a new
// process resumes the session and finishes a turn.
func checkResumes(t *testing.T, dir, cwd string) []byte {
	t.Helper()
	raw, err := os.ReadFile(home.Session(dir).Transcript())
	if err != nil || !json.Valid(raw) {
		t.Fatalf("transcript after the kill: %v\n%s", err, raw)
	}
	a := &app{stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, cwd: cwd}
	var errb strings.Builder
	a.stderr = &errb
	if rc := a.main([]string{"--resume", filepath.Base(dir), "-p", "go on"}); rc != 0 {
		t.Fatalf("resume: rc=%d %s", rc, errb.String())
	}
	after, _ := os.ReadFile(home.Session(dir).Transcript())
	if !json.Valid(after) || !strings.Contains(string(after), "go on") {
		t.Fatalf("transcript after the resume:\n%s", after)
	}
	return after
}

// TestCrashMidTurnLeavesNoOrphans (A30): the harness is killed (TerminateProcess
// / SIGKILL) while a command of its turn runs; the command stops with it, the
// transcript is valid JSON and a new process resumes the session, the
// resume not taking the cut turn for an edit of the transcript by hand.
func TestCrashMidTurnLeavesNoOrphans(t *testing.T) {
	_, cwd := crashHome(t, controltest.Step{Command: "i=0; while true; do i=$((i+1)); echo $i > alive.txt; sleep 0.1; done"},
		controltest.Step{Text: "resumed"})
	child := startChild(t, cwd, nil, "-p", "loop")
	alive := filepath.Join(cwd, "alive.txt")
	waitFile(t, alive, 60*time.Second)
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = child.Process.Wait()
	time.Sleep(500 * time.Millisecond) // a dying tree gets a moment
	before, _ := os.ReadFile(alive)
	time.Sleep(time.Second)
	if now, _ := os.ReadFile(alive); string(now) != string(before) {
		t.Fatalf("the command outlived the harness: %s -> %s", strings.TrimSpace(string(before)), strings.TrimSpace(string(now)))
	}
	after := checkResumes(t, onlySession(t), cwd)
	if strings.Contains(string(after), "edited transcript.json") {
		t.Fatalf("the resume took the cut turn for an edit by hand:\n%s", after)
	}
}

// TestCrashMidWriteKeepsTheTranscript (A30): the harness is killed halfway
// through writing transcript.json; the previous transcript is whole and a new
// process resumes the session.
func TestCrashMidWriteKeepsTheTranscript(t *testing.T) {
	_, cwd := crashHome(t, controltest.Step{Text: "first answer"}, controltest.Step{Text: "stall here"},
		controltest.Step{Text: "resumed"})
	a := &app{stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, cwd: cwd}
	if rc := a.main([]string{"-p", "one"}); rc != 0 {
		t.Fatal("first turn failed")
	}
	dir := onlySession(t)
	mark := filepath.Join(t.TempDir(), "stalled.mark")
	child := startChild(t, cwd, []string{crashStallMark + "=" + mark}, "--resume", filepath.Base(dir), "-p", "two")
	waitFile(t, mark, 60*time.Second)
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = child.Process.Wait()
	now, _ := os.ReadFile(home.Session(dir).Transcript())
	if !json.Valid(now) || !strings.Contains(string(now), "first answer") || !strings.Contains(string(now), `"two"`) ||
		strings.Contains(string(now), "stall") {
		t.Fatalf("transcript.json after the cut write:\n%s", now)
	}
	tmps, _ := filepath.Glob(filepath.Join(dir, ".transcript.json.*.tmp"))
	t.Logf("left by the cut write: %v", names(tmps))
	after := checkResumes(t, dir, cwd)
	if !strings.Contains(string(after), "first answer") {
		t.Fatalf("lost the first turn:\n%s", after)
	}
}

func names(paths []string) []string {
	out := []string{}
	for _, p := range paths {
		out = append(out, fmt.Sprint(filepath.Base(p)))
	}
	return out
}
