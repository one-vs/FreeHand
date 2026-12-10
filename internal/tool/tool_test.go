package tool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/proc"
)

func TestTruncateMiddle(t *testing.T) {
	cases := []struct {
		text  string
		limit int
		path  string
		want  string
	}{
		{"abcdef", 10, "f", "abcdef"},
		{"abcdef", 6, "f", "abcdef"},
		{"abcdef", 0, "f", "abcdef"},
		{"abcdef", -1, "f", "abcdef"},
		{"abcdefghij", 4, "/o/t001_c1.txt", "ab\n…[6 chars truncated; full output: /o/t001_c1.txt]…\nij"},
		{"abcdefghij", 5, "", "ab\n…[5 chars truncated]…\nhij"},
		{"абвгдеёжзи", 4, "", "аб\n…[6 chars truncated]…\nзи"},
		{"a😀b😀c", 2, "", "a\n…[3 chars truncated]…\nc"},
	}
	for _, c := range cases {
		if got := TruncateMiddle(c.text, c.limit, c.path); got != c.want {
			t.Errorf("TruncateMiddle(%q,%d) = %q want %q", c.text, c.limit, got, c.want)
		}
	}
}

func TestParseTimeout(t *testing.T) {
	cases := []struct {
		raw  any
		conf float64
		want int
		msg  string
	}{
		{nil, 0, 120, ""},
		{nil, 30, 30, ""},
		{float64(5), 0, 5, ""},
		{5.9, 0, 5, ""},
		{"7", 0, 7, ""},
		{"2.5", 0, 2, ""},
		{float64(86400), 0, 86400, ""},
		{float64(0), 0, 0, "bash: timeout_s must be between 1 and 86400 seconds, got 0; the command was not run"},
		{0.5, 0, 0, "bash: timeout_s must be between 1 and 86400 seconds, got 0; the command was not run"},
		{float64(86401), 0, 0, "bash: timeout_s must be between 1 and 86400 seconds, got 86401; the command was not run"},
		{float64(-3), 0, 0, "bash: timeout_s must be between 1 and 86400 seconds, got -3; the command was not run"},
		{"soon", 0, 0, `bash: timeout_s must be a number of seconds, got "soon"; the command was not run`},
		{[]any{1.0}, 0, 0, `bash: timeout_s must be a number of seconds, got [1]; the command was not run`},
	}
	for _, c := range cases {
		got, msg := parseTimeout(c.raw, c.conf)
		if got != c.want || msg != c.msg {
			t.Errorf("parseTimeout(%v,%v) = %d,%q want %d,%q", c.raw, c.conf, got, msg, c.want, c.msg)
		}
	}
}

func TestReadOutputHeadTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big.txt")
	data := []byte(strings.Repeat("h", readPart) + strings.Repeat("m", 1234) + strings.Repeat("t", readPart))
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readOutput(p)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("h", readPart) + "\n…[1234 bytes omitted here; full output: " + p + "]…\n" + strings.Repeat("t", readPart)
	if got != want {
		t.Fatalf("head/tail read mismatch (len %d vs %d)", len(got), len(want))
	}
	exact := filepath.Join(t.TempDir(), "exact.txt")
	if err := os.WriteFile(exact, []byte(strings.Repeat("x", readWhole)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := readOutput(exact); len(got) != readWhole {
		t.Fatalf("file of exactly 4,000,000 bytes must be read whole, got %d", len(got))
	}
}

func TestDecodeReplace(t *testing.T) {
	if got := decodeReplace([]byte{'a', 0xff, 'b'}); got != "a�b" {
		t.Fatalf("got %q", got)
	}
}

func TestOutPath(t *testing.T) {
	if got := OutPath("o", 7, 2); got != filepath.Join("o", "t007_c2.txt") {
		t.Fatal(got)
	}
	if got := OutPath("o", 1234, 0); got != filepath.Join("o", "t1234_c0.txt") {
		t.Fatal(got)
	}
}

func ptr[T any](v T) *T { return &v }

func TestFilterEnv(t *testing.T) {
	base := []string{"PATH=/bin", "HOME=/h", "OPENAI_API_KEY=k", "my_secret=s", "GH_TOKEN=t", "FOO=1", "FOOBAR=2", "BAZ=3"}
	cases := []struct {
		name   string
		policy *EnvPolicy
		want   []string
	}{
		{"nil", nil, base},
		{"empty", &EnvPolicy{}, base},
		{"defaults kept unless explicitly false", &EnvPolicy{IgnoreDefaultExcludes: ptr(true)}, base},
		{"default excludes", &EnvPolicy{IgnoreDefaultExcludes: ptr(false)},
			[]string{"PATH=/bin", "HOME=/h", "FOO=1", "FOOBAR=2", "BAZ=3"}},
		{"core", &EnvPolicy{Inherit: "Core"}, []string{"PATH=/bin", "HOME=/h"}},
		{"none+set", &EnvPolicy{Inherit: "none", Set: map[string]any{"A": "x", "N": 2.0, "F": 1.5, "B": true, "Z": nil}},
			[]string{"A=x", "B=True", "F=1.5", "N=2"}},
		{"exclude glob case-insensitive", &EnvPolicy{Exclude: []string{"foo*", "b?z"}},
			[]string{"PATH=/bin", "HOME=/h", "OPENAI_API_KEY=k", "my_secret=s", "GH_TOKEN=t"}},
		{"include_only", &EnvPolicy{IncludeOnly: []string{"[FP]*"}}, []string{"PATH=/bin", "FOO=1", "FOOBAR=2"}},
		{"include_only negated class", &EnvPolicy{IncludeOnly: []string{"[!A-Z]*"}}, nil},
		{"set overrides", &EnvPolicy{Set: map[string]any{"FOO": "9"}},
			[]string{"PATH=/bin", "HOME=/h", "OPENAI_API_KEY=k", "my_secret=s", "GH_TOKEN=t", "FOO=9", "FOOBAR=2", "BAZ=3"}},
	}
	for _, c := range cases {
		got := FilterEnv(slices.Clone(base), c.policy)
		g, w := slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(c.want))
		if !slices.Equal(g, w) {
			t.Errorf("%s: got %v want %v", c.name, g, w)
		}
	}
}

func TestParseHooks(t *testing.T) {
	var v any
	_ = json.Unmarshal([]byte(`[" a ", {"command": "b", "timeout_s": 500}, {"command": "c", "timeout_s": 0.1},
		{"command": "d", "timeout_s": "x"}, {"command": " "}, 5]`), &v)
	got := ParseHooks(v)
	want := []Hook{{"a", 15}, {"b", 120}, {"c", 1}, {"d", 15}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := ParseHooks("x"); !slices.Equal(got, []Hook{{"x", 15}}) {
		t.Fatal(got)
	}
	if ParseHooks(nil) != nil {
		t.Fatal("nil")
	}
}

// ---- running commands ----

func needShell(t *testing.T) proc.Shell {
	t.Helper()
	sh, err := proc.FindShell()
	if err != nil {
		t.Skip(err)
	}
	return sh
}

func request(t *testing.T, cmd string) BashRequest {
	dir := t.TempDir()
	return BashRequest{
		Command:    cmd,
		Workdir:    filepath.Join(dir, "work"),
		OutFile:    filepath.Join(dir, "t001_c0.txt"),
		SessionDir: dir,
	}
}

var exitTail = regexp.MustCompile(`\[exit (-?\d+), \d+\.\ds\]$`)

func TestBashBasic(t *testing.T) {
	needShell(t)
	r, err := Bash(context.Background(), request(t, `echo "hi there"; echo err >&2; printf 'x\n\n'; exit 3`))
	if err != nil {
		t.Fatal(err)
	}
	if !r.Ran || r.ExitCode != 3 || r.Killed {
		t.Fatalf("%+v", r)
	}
	body := exitTail.ReplaceAllString(r.Text, "[exit $1]")
	if body != "hi there\nerr\nx\n[exit 3]" {
		t.Fatalf("text %q", r.Text)
	}
	full, _ := os.ReadFile(r.OutFile)
	if !strings.HasPrefix(string(full), "$ echo \"hi there\"") {
		t.Fatalf("out file %q", full)
	}
}

func TestBashEmptyOutputAndStdin(t *testing.T) {
	needShell(t)
	r, err := Bash(context.Background(), request(t, `cat; true`))
	if err != nil {
		t.Fatal(err)
	}
	if !exitTail.MatchString(r.Text) || strings.Contains(r.Text, "\n") {
		t.Fatalf("text %q", r.Text)
	}
}

func TestBashWorkdirAndSession(t *testing.T) {
	sh := needShell(t)
	req := request(t, `pwd; echo "S=$FREEHAND_SESSION"`)
	r, err := Bash(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text, "S="+sh.HostPath(req.SessionDir)+"\n") {
		t.Fatalf("text %q", r.Text)
	}
	if _, err := os.Stat(req.Workdir); err != nil {
		t.Fatal("workdir not created")
	}
	if !strings.HasSuffix(strings.SplitN(r.Text, "\n", 2)[0], "/work") {
		t.Fatalf("command did not run in workdir: %q", r.Text)
	}
}

func TestBashEnvPolicy(t *testing.T) {
	needShell(t)
	req := request(t, `echo "k=${FH_TEST_API_KEY-unset} o=${FH_TEST_OTHER-unset}"`)
	req.Env = append(os.Environ(), "FH_TEST_API_KEY=sekrit", "FH_TEST_OTHER=ok")
	req.EnvPolicy = &EnvPolicy{IgnoreDefaultExcludes: ptr(false)}
	r, err := Bash(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Text, "k=unset o=ok\n") {
		t.Fatalf("text %q", r.Text)
	}
}

func TestBashTruncates(t *testing.T) {
	needShell(t)
	req := request(t, `i=0; while [ $i -lt 2000 ]; do echo "line $i"; i=$((i+1)); done`)
	req.MaxChars = 100
	r, err := Bash(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Text, "line 0\nline 1\n") || !strings.Contains(r.Text, " chars truncated; full output: "+req.OutFile+"]…\n") ||
		!strings.Contains(r.Text, "line 1999\n[exit 0, ") {
		t.Fatalf("text %q", r.Text)
	}
	if r.Chars <= 100 {
		t.Fatalf("chars %d", r.Chars)
	}
}

func TestBashBadTimeoutNotRun(t *testing.T) {
	req := request(t, `touch should-not-exist`)
	req.Timeout = float64(0)
	r, err := Bash(context.Background(), req)
	if err != nil || r.Ran || !strings.HasPrefix(r.Text, "bash: timeout_s must be between") {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestBashHookBlocks(t *testing.T) {
	needShell(t)
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen.json")
	sh, _ := proc.FindShell()
	pre := []Hook{
		{Command: "cat > '" + sh.HostPath(seen) + "'", TimeoutS: 15},
		{Command: "echo out-reason; echo 'no rm please' >&2; exit 3", TimeoutS: 15},
		{Command: "echo never > '" + sh.HostPath(filepath.Join(dir, "third")) + "'", TimeoutS: 15},
	}
	req := request(t, `echo ran`)
	req.PreBash = func(ctx context.Context, cmd string) string {
		return RunHooks(ctx, pre, EventPreBash, []Field{{"session", "s1"}, {"cwd", dir}, {"command", cmd}}, dir, true)
	}
	r, err := Bash(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r.Ran || r.Text != "bash: blocked by hook: no rm please" {
		t.Fatalf("%+v", r)
	}
	b, _ := os.ReadFile(seen)
	var ev map[string]any
	if err := json.Unmarshal(b, &ev); err != nil || ev["event"] != "pre_bash" || ev["command"] != "echo ran" || ev["session"] != "s1" {
		t.Fatalf("payload %q err %v", b, err)
	}
	if !strings.HasPrefix(string(b), `{"event": "pre_bash", "session": "s1", `) {
		t.Fatalf("payload order %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "third")); err == nil {
		t.Fatal("hooks after a blocking one must not run")
	}
}

func TestHookReasons(t *testing.T) {
	needShell(t)
	cases := []struct {
		hook Hook
		want string
	}{
		{Hook{"exit 0", 15}, ""},
		{Hook{"echo only-stdout; exit 1", 15}, "only-stdout"},
		{Hook{"exit 4", 15}, "hook exited with status 4"},
		{Hook{"sleep 30", 1}, "hook timed out after 1s"},
	}
	for _, c := range cases {
		start := time.Now()
		got := RunHooks(context.Background(), []Hook{c.hook}, EventPreBash, nil, "", true)
		if got != c.want {
			t.Errorf("%q: got %q want %q", c.hook.Command, got, c.want)
		}
		if time.Since(start) > 10*time.Second {
			t.Errorf("%q took %v", c.hook.Command, time.Since(start))
		}
	}
	if got := RunHooks(context.Background(), []Hook{{"exit 1", 15}}, EventPostBash, nil, "", false); got != "" {
		t.Errorf("non-blocking hook reported %q", got)
	}
}

func TestBashPostHook(t *testing.T) {
	needShell(t)
	req := request(t, `exit 5`)
	var gotCode = -100
	req.PostBash = func(_ context.Context, _ string, code int, _ time.Duration) { gotCode = code }
	if _, err := Bash(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if gotCode != 5 {
		t.Fatalf("post hook got %d", gotCode)
	}
}

func TestBashCancel(t *testing.T) {
	needShell(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	_, err := Bash(ctx, request(t, `sleep 1000`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("cancel took %v", d)
	}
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

// TestKillTree is acceptance check A5: a timed-out command and every
// background process it started are gone 2 s after the kill.
func TestKillTree(t *testing.T) {
	sh := needShell(t)
	if sh.Kind == proc.KindWSL {
		t.Skip("WSL pids are not host pids")
	}
	pid := `echo "pid $!"`
	if sh.Kind == proc.KindGitBash {
		pid = `echo "pid $(cat /proc/$!/winpid)"`
	}
	req := request(t, "sleep 1000 & "+pid+"; sleep 1000 & "+pid+"; sleep 1000")
	// Starting a login shell alone takes over a second on a loaded machine.
	req.Timeout = float64(5)
	killAt := time.Now().Add(5 * time.Second)
	r, err := Bash(context.Background(), req)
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
	for _, p := range survivors(pids, killAt) {
		t.Errorf("descendant %d still alive", p)
	}
	if runtime.GOOS == "windows" {
		if n := countSleeps(pids, killAt); n != 0 {
			t.Errorf("%d sleep processes from the tree still running", n)
		}
	}
}
