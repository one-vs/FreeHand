package home

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Helper modes run when the test binary is re-executed as a child process.
const helperEnv = "HOME_TEST_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(m.Run())
	case "hold":
		helperHold()
	case "count":
		helperCount()
	case "write":
		helperWrite()
	}
	os.Exit(0)
}

// helperHold takes the lock, says "locked" on stdout and holds it until stdin closes.
func helperHold() {
	l, err := Lock(os.Getenv("LOCK_PATH"))
	if err != nil {
		fmt.Println("error", err)
		os.Exit(2)
	}
	fmt.Println("locked")
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = l.Unlock()
}

// helperCount increments a counter file N times, each read-modify-write under the lock.
func helperCount() {
	n, _ := strconv.Atoi(os.Getenv("COUNT_N"))
	path := os.Getenv("COUNT_PATH")
	for range n {
		err := WithLock(os.Getenv("LOCK_PATH"), func() error {
			b, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			v, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			return WriteFile(path, []byte(strconv.Itoa(v+1)), ModeFile)
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
}

// helperWrite rewrites the target forever, alternating two large payloads.
func helperWrite() {
	path := os.Getenv("WRITE_PATH")
	size, _ := strconv.Atoi(os.Getenv("WRITE_SIZE"))
	a, b := bytes.Repeat([]byte{'a'}, size), bytes.Repeat([]byte{'b'}, size)
	for i := 0; ; i++ {
		data := a
		if i%2 == 1 {
			data = b
		}
		if err := WriteFile(path, data, ModeFile); err == nil && i == 1 {
			fmt.Println("writing")
		}
	}
}

func child(t *testing.T, mode string, env ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(os.Environ(), append([]string{helperEnv + "=" + mode}, env...)...)
	return cmd
}

func TestDir(t *testing.T) {
	t.Setenv(EnvHome, filepath.Join("x", "y"))
	if got := Dir(); got != filepath.Join("x", "y") {
		t.Fatalf("Dir() = %q", got)
	}
	if got := ConfigPath(); got != filepath.Join("x", "y", "config.json") {
		t.Fatalf("ConfigPath() = %q", got)
	}
	if got := SessionPath("s1"); got != filepath.Join("x", "y", "sessions", "s1") {
		t.Fatalf("SessionPath() = %q", got)
	}
	t.Setenv(EnvHome, "")
	u, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	if got := Dir(); got != filepath.Join(u, ".freehand") {
		t.Fatalf("Dir() with empty env = %q", got)
	}
}

func TestSessionLayout(t *testing.T) {
	s := Session(filepath.Join("h", "sessions", "id"))
	cases := map[string]string{
		s.Transcript(): filepath.Join("h", "sessions", "id", "transcript.json"),
		s.Meta():       filepath.Join("h", "sessions", "id", ".state", "meta.json"),
		s.LastGood():   filepath.Join("h", "sessions", "id", ".state", "transcript.last_good.json"),
		s.Journal():    filepath.Join("h", "sessions", "id", "log", "journal.jsonl"),
		s.Lock():       filepath.Join("h", "sessions", "id", ".state", "session.lock"),
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q want %q", got, want)
		}
	}
}

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "f.json")
	if err := WriteFile(p, []byte("one"), ModeFile); err != nil {
		t.Fatal(err)
	}
	if err := WriteSecret(p, []byte("two")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != "two" {
		t.Fatalf("read %q, %v", b, err)
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(p)
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v, want 0600", st.Mode().Perm())
		}
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Fatalf("temporary files left behind: %v", ents)
	}
}

func TestTryLockInProcess(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	l, err := TryLock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("second TryLock: %v, want ErrLocked", err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatal("second Unlock:", err)
	}
	l2, err := TryLock(p)
	if err != nil {
		t.Fatal("after unlock:", err)
	}
	_ = l2.Unlock()
}

// Shared holders hold at once; the exclusive lock waits for all of them, and
// a shared one waits for the exclusive holder.
func TestSharedLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	a, err := SharedLock(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := SharedLock(p)
	if err != nil {
		t.Fatal("a second shared holder:", err)
	}
	if _, err := TryLock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("exclusive while shared: %v, want ErrLocked", err)
	}
	_ = a.Unlock()
	if _, err := TryLock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("exclusive while one shared holder is left: %v", err)
	}
	_ = b.Unlock()
	x, err := TryLock(p)
	if err != nil {
		t.Fatal("exclusive after the shared holders:", err)
	}
	got := make(chan struct{})
	go func() {
		s, err := SharedLock(p)
		if err == nil {
			_ = s.Unlock()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("shared lock taken while held exclusively")
	case <-time.After(200 * time.Millisecond):
	}
	_ = x.Unlock()
	<-got
}

// Another process holds the lock: TryLock fails, Lock waits until it is released.
func TestLockAcrossProcesses(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.lock")
	cmd := child(t, "hold", "LOCK_PATH="+p)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "locked" {
		_ = cmd.Process.Kill()
		t.Fatalf("child: %q %v", line, err)
	}
	if _, err := TryLock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryLock while child holds: %v", err)
	}
	got := make(chan error, 1)
	go func() {
		l, err := Lock(p)
		if err == nil {
			err = l.Unlock()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("Lock returned while child holds it: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	_ = stdin.Close()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Lock did not return after the child released it")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// Several processes race for the lock around a read-modify-write; no update is lost.
func TestLockSerializesProcesses(t *testing.T) {
	dir := t.TempDir()
	const procs, n = 4, 40
	var cmds []*exec.Cmd
	for range procs {
		cmd := child(t, "count", "LOCK_PATH="+filepath.Join(dir, "c.lock"),
			"COUNT_PATH="+filepath.Join(dir, "count"), "COUNT_N="+strconv.Itoa(n))
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "count"))
	if string(b) != strconv.Itoa(procs*n) {
		t.Fatalf("count = %s, want %d", b, procs*n)
	}
}

// A writer killed at an arbitrary moment leaves either the old or the new file, whole.
func TestKillDuringWrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "target.json")
	const size = 4 << 20
	for round := range 3 {
		cmd := child(t, "write", "WRITE_PATH="+p, "WRITE_SIZE="+strconv.Itoa(size))
		stdout, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
			_ = cmd.Process.Kill()
			t.Fatal(err)
		}
		time.Sleep(time.Duration(20+round*37) * time.Millisecond)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) != size || (!bytes.Equal(b, bytes.Repeat(b[:1], size))) || (b[0] != 'a' && b[0] != 'b') {
			t.Fatalf("round %d: torn file of %d bytes", round, len(b))
		}
	}
}

func TestFormatJSONMatchesFixtures(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "compat", "jsonfmt")
	src, err := os.ReadFile(filepath.Join(dir, "source.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		file  string
		ascii bool
	}{{"utf8.json", false}, {"ascii.json", true}} {
		want, err := os.ReadFile(filepath.Join(dir, tc.file))
		if err != nil {
			t.Fatal(err)
		}
		for name, in := range map[string][]byte{"compact": src, "formatted": want} {
			got, err := FormatJSON(in, tc.ascii)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s from %s:\n got %s\nwant %s", tc.file, name, got, want)
			}
		}
	}
}

func TestFormatJSONErrors(t *testing.T) {
	for _, in := range []string{``, `{`, `{"a":1} x`, `[1,]`} {
		if _, err := FormatJSON([]byte(in), false); err == nil {
			t.Errorf("FormatJSON(%q) succeeded", in)
		}
	}
}

func TestWriteJSONReturnsWrittenBytes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.json")
	out, err := WriteJSON(p, []byte(`{"items":[{"x":"ü"}]}`), ModeFile)
	if err != nil {
		t.Fatal(err)
	}
	disk, _ := os.ReadFile(p)
	if !bytes.Equal(out, disk) || string(disk) != "{\n \"items\": [\n  {\n   \"x\": \"ü\"\n  }\n ]\n}\n" {
		t.Fatalf("got %q", disk)
	}
}
