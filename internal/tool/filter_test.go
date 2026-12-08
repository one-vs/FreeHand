package tool

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestMain lets the test binary act as an external filter when
// FREEHAND_TEST_FILTER is set: "upper" upper-cases stdin, "fail" exits 1,
// "hang" sleeps, "empty" writes nothing.
func TestMain(m *testing.M) {
	switch os.Getenv("FREEHAND_TEST_FILTER") {
	case "":
		os.Exit(m.Run())
	case "upper":
		b, _ := io.ReadAll(os.Stdin)
		os.Stdout.WriteString(strings.ToUpper(string(b)))
		os.Exit(0)
	case "fail":
		os.Stdout.WriteString("partial")
		os.Exit(1)
	case "hang":
		time.Sleep(time.Hour)
	case "empty":
		os.Exit(0)
	}
}

func selfFilter(t *testing.T, mode string) External {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FREEHAND_TEST_FILTER", mode)
	return External{Argv: []string{exe}, Timeout: 2 * time.Second}
}

func TestFilterCleanIdentity(t *testing.T) {
	for _, s := range []string{"", "a", "a\n", "hi there\nerr\nx\n\n", "a\r\nb\r\n", "x\n\ny\n\nz", "dup\ndup\n", "\n\n"} {
		if got := CleanText(s); got != s {
			t.Errorf("CleanText(%q) = %q", s, got)
		}
	}
}

func TestFilterClean(t *testing.T) {
	cases := []struct{ in, want string }{
		{"\x1b[1;31merror\x1b[0m: x\n", "error: x\n"},
		{"\x1b]0;title\x07plain\n", "plain\n"},
		{"\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\\n", "link\n"},
		{"10%\r50%\r100%\ndone\n", "100%\ndone\n"},
		{"get 10%\r\x1b[2Kget 100%\r\n", "get 100%\r\n"},
		{"tail 1%\r", "tail 1%"},
		{"a\nb\nb\nb\nb\nc\n", "a\nb\n… repeated 3 times\nc\n"},
		{"w\r\nw\r\nw\r\n", "w\r\n… repeated 2 times\r\n"},
	}
	for _, c := range cases {
		if got := CleanText(c.in); got != c.want {
			t.Errorf("CleanText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func localPriority(t *testing.T) *Priority {
	t.Helper()
	p, err := NewPriority(DefaultFilterConfig(ProfileLocalEngine))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFilterMatchIgnore(t *testing.T) {
	p := localPriority(t)
	for line, want := range map[string]int{
		"Done: 0 errors, 0 warnings":                       0,
		"lint x: errors: 0, warnings: 0":                   0,
		"Build succeeded with 0 error(s) and 0 warning(s)": 0,
		"check ok (no errors found)":                       0,
		"bundle a.js 12 kB, failed=0":                      0,
		"gcc -Werror -Wall main.c":                         0,
		"=== 1 failed, 0 errors in 2s":                     2,
		"    2 Error(s)":                                   2,
		"--- FAIL: TestX (0.00s)":                          2,
		"main.go:3:5: undefined: x":                        1,
		"npm WARN deprecated x@1":                          1,
		"warning: unused variable":                         1,
		"compiling foo":                                    0,
	} {
		if got := p.Match(line); got != want {
			t.Errorf("Match(%q) = %d, want %d", line, got, want)
		}
	}
}

func TestFilterPriorityUnderLimit(t *testing.T) {
	p := localPriority(t)
	s := strings.Repeat("ok\n", 120)
	if got := p.Filter(context.Background(), s, "/o"); got != s {
		t.Fatalf("changed: %q", got)
	}
}

func checkLimits(t *testing.T, name, out string) {
	t.Helper()
	lines := strings.Count(strings.TrimSuffix(out, "\n"), "\n") + 1
	if lines > 120 || len(out) > 8*1024 {
		t.Errorf("%s: %d lines, %d bytes exceed the local-engine limit", name, lines, len(out))
	}
}

// TestFilterPriorityShare checks R17: when marked lines exceed their share,
// the first and the last marked blocks survive and the limits hold.
func TestFilterPriorityShare(t *testing.T) {
	p := localPriority(t)
	var sb strings.Builder
	sb.WriteString("first line\n")
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&sb, "step %d\n", i)
		if i%10 == 0 {
			fmt.Fprintf(&sb, "error: problem %d\n", i)
		}
	}
	sb.WriteString("last line\n")
	out := p.Filter(context.Background(), sb.String(), "/full/out.txt")
	checkLimits(t, "share", out)
	for _, want := range []string{"first line\n", "error: problem 0\n", "error: problem 1990\n", "last line\n", "lines omitted, full output: /full/out.txt]"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if n := strings.Count(out, "error: problem"); n < 10 {
		t.Errorf("only %d error lines kept", n)
	}
}

func TestFilterPriorityChars(t *testing.T) {
	p, err := NewPriority(DefaultFilterConfig(ProfileCloud))
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&sb, "line %d of the build output\n", i)
	}
	sb.WriteString("panic: boom\n")
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&sb, "more %d\n", i)
	}
	out := p.Filter(context.Background(), sb.String(), "/o")
	if n := utf8.RuneCountInString(out); n > DefaultMaxChars {
		t.Errorf("%d chars", n)
	}
	if !strings.Contains(out, "\npanic: boom\n") || !strings.HasPrefix(out, "line 0 ") || !strings.HasSuffix(out, "more 4999\n") {
		t.Errorf("bad output")
	}
}

type corpusRow struct {
	name       string
	raw, shown int
}

// TestFilterCorpus is acceptance check A15: on every log of the corpus the
// local-engine filter saves at least 60% of the characters and keeps every
// line listed in the matching .keep file.
func TestFilterCorpus(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "outputs")
	logs, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	if len(logs) < 8 {
		t.Fatalf("corpus has %d logs", len(logs))
	}
	f, err := NewOutputFilter(DefaultFilterConfig(ProfileLocalEngine))
	if err != nil {
		t.Fatal(err)
	}
	var rows []corpusRow
	var totRaw, totShown int
	for _, path := range logs {
		name := strings.TrimSuffix(filepath.Base(path), ".log")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		keep, err := os.ReadFile(strings.TrimSuffix(path, ".log") + ".keep")
		if err != nil {
			t.Fatal(err)
		}
		out := f.Filter(context.Background(), string(raw), "/log/outputs/t001_c0.txt")
		checkLimits(t, name, out)
		var got []string
		for _, l := range strings.Split(out, "\n") {
			got = append(got, strings.TrimSuffix(l, "\r"))
		}
		for _, want := range strings.Split(strings.TrimRight(strings.ReplaceAll(string(keep), "\r", ""), "\n"), "\n") {
			if !slices.Contains(got, want) {
				t.Errorf("%s: lost line %q", name, want)
			}
		}
		r := corpusRow{name, utf8.RuneCount(raw), utf8.RuneCountInString(out)}
		rows = append(rows, r)
		totRaw += r.raw
		totShown += r.shown
		if s := 1 - float64(r.shown)/float64(r.raw); s < 0.6 {
			t.Errorf("%s: saved %.1f%%, want >= 60%%", name, 100*s)
		}
	}
	rows = append(rows, corpusRow{"TOTAL", totRaw, totShown})
	for _, r := range rows {
		t.Logf("%-18s raw %6d  shown %5d  saved %5.1f%%", r.name, r.raw, r.shown, 100*(1-float64(r.shown)/float64(r.raw)))
	}
}

func TestFilterExternal(t *testing.T) {
	ctx := context.Background()
	if got := selfFilter(t, "upper").Filter(ctx, "abc\n", ""); got != "ABC\n" {
		t.Fatalf("upper: %q", got)
	}
	for _, mode := range []string{"fail", "empty", "hang"} {
		start := time.Now()
		if got := selfFilter(t, mode).Filter(ctx, "abc\n", ""); got != "abc\n" {
			t.Errorf("%s: %q", mode, got)
		}
		if d := time.Since(start); d > 6*time.Second {
			t.Errorf("%s took %v", mode, d)
		}
	}
	missing := External{Argv: []string{filepath.Join(t.TempDir(), "no-such-filter")}}
	if got := missing.Filter(ctx, "abc", ""); got != "abc" {
		t.Errorf("missing: %q", got)
	}
}

func TestFilterConfigParse(t *testing.T) {
	c, err := ParseFilterConfig([]byte(`{"patterns":["BOOM"],"context":1,"max_lines":10,"command":"rtk --compact","timeout":3}`), ProfileLocalEngine)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Patterns, []string{"BOOM"}) || c.Context != 1 || c.MaxLines != 10 || c.MaxBytes != 8192 ||
		!slices.Equal(c.Command, Argv{"rtk", "--compact"}) || c.TimeoutS != 3 || len(c.Ignore) == 0 {
		t.Fatalf("%+v", c)
	}
	c, err = ParseFilterConfig([]byte(`{"command":["a b","c"]}`), ProfileCloud)
	if err != nil || !slices.Equal(c.Command, Argv{"a b", "c"}) || c.MaxChars != DefaultMaxChars || c.MaxLines != 0 {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err = ParseFilterConfig(nil, ""); err != nil || c.MaxChars != DefaultMaxChars {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err = ParseFilterConfig([]byte(`{"command":5}`), ProfileCloud); err == nil {
		t.Fatal("bad command accepted")
	}
	c, _ = ParseFilterConfig([]byte(`{"patterns":["("]}`), ProfileCloud)
	if _, err := NewOutputFilter(c); err == nil {
		t.Fatal("bad pattern accepted")
	}
}

// TestBashFilterBrokenExternal: a failing external filter leaves the call
// working with the result of the earlier stages.
func TestBashFilterBrokenExternal(t *testing.T) {
	needShell(t)
	c := DefaultFilterConfig(ProfileLocalEngine)
	c.Command = Argv{filepath.Join(t.TempDir(), "missing-filter")}
	f, err := NewOutputFilter(c)
	if err != nil {
		t.Fatal(err)
	}
	req := request(t, `printf '\033[31mred\033[0m\n'; i=0; while [ $i -lt 300 ]; do echo "line $i"; i=$((i+1)); done; echo "error: bad"; exit 2`)
	req.Filter = Chain{f, selfFilter(t, "hang")}
	r, err := Bash(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Text, "red\nline 0\n") || !strings.Contains(r.Text, "\nerror: bad\n[exit 2, ") ||
		!strings.Contains(r.Text, "lines omitted, full output: "+req.OutFile+"]") {
		t.Fatalf("text %q", r.Text)
	}
}

func TestBashCleansByDefault(t *testing.T) {
	needShell(t)
	r, err := Bash(context.Background(), request(t, `printf '\033[1mbold\033[0m\n'; printf '1%%\r50%%\r100%%\n'; for i in 1 2 3 4; do echo same; done`))
	if err != nil {
		t.Fatal(err)
	}
	body := exitTail.ReplaceAllString(r.Text, "[exit $1]")
	if body != "bold\n100%\nsame\n… repeated 3 times\n[exit 0]" {
		t.Fatalf("text %q", r.Text)
	}
}
