package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
)

// useStatsRoots points the Codex and Claude Code roots at fresh temporary
// directories for one test.
func useStatsRoots(t *testing.T) (codex, claude string) {
	t.Helper()
	oldCodex, oldClaude := codexRoot, claudeRoot
	t.Cleanup(func() { codexRoot, claudeRoot = oldCodex, oldClaude })
	dir := t.TempDir()
	codexRoot, claudeRoot = filepath.Join(dir, "codex", "sessions"), filepath.Join(dir, "claude", "projects")
	return codexRoot, claudeRoot
}

// writeLog writes a JSONL log and sets its modification time.
func writeLog(t *testing.T, path string, mtime time.Time, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func codexContext(model string) string {
	return `{"timestamp":"2026-12-10T10:00:00Z","type":"turn_context","payload":{"cwd":"/x","model":"` + model + `"}}`
}

func codexTokens(input, cached, written, output string) string {
	return `{"timestamp":"2026-12-10T10:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{` +
		`"total_token_usage":{"input_tokens":` + input + `,"cached_input_tokens":` + cached +
		`,"cache_write_input_tokens":` + written + `,"output_tokens":` + output + `},` +
		`"last_token_usage":{"input_tokens":1,"output_tokens":1}},"rate_limits":null}}`
}

const codexNoInfo = `{"timestamp":"2026-12-10T10:00:02Z","type":"event_msg","payload":{"type":"token_count","info":null}}`

func claudeEntry(id, request, model, input, read, written, output string) string {
	return `{"type":"assistant","requestId":"` + request + `","sessionId":"s","message":{"id":"` + id +
		`","role":"assistant","model":"` + model + `","content":[],"usage":{"input_tokens":` + input +
		`,"cache_read_input_tokens":` + read + `,"cache_creation_input_tokens":` + written +
		`,"output_tokens":` + output + `}}}`
}

const claudeUser = `{"type":"user","message":{"role":"user","content":"hi"}}`

// statsRows runs stats and returns its lines with the spacing of each collapsed.
func statsRows(t *testing.T, e *env, argv ...string) []string {
	t.Helper()
	rc, out, errs := e.run(t, "", append([]string{"stats"}, argv...)...)
	if rc != 0 || errs != "" {
		t.Fatalf("stats %v rc=%d err=%q out=%q", argv, rc, errs, out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return lines
}

func wantRows(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("stats:\n got %q\nwant %q", got, want)
	}
}

const statsHeader = " sessions calls input cached output est. cost at API prices"

func TestStatsCommandAddsUpCodexAndClaudeCodeByToolAndByModel(t *testing.T) {
	e := newEnv(t)
	codex, claude := useStatsRoots(t)
	now := time.Now()
	fakeSession(t, e.home, "20261210-100000-aaaaaa", "gpt-6.1-sol", `{"turn": 1, "model_calls": 1, "input_tokens": 300000, `+
		`"cached_tokens": 0, "output_tokens": 1000, "cost_usd": 1.0}`, now.Add(-time.Hour))
	// A price only models.json knows.
	models := `{"models": {"house-model": {"pricing": {"input": 0.000001, "cached_input": 0.0000001, "output": 0.000002}}}}`
	if err := os.WriteFile(home.ModelsPath(), []byte(models), 0o644); err != nil {
		t.Fatal(err)
	}

	// Codex at $2 / $0.10 cached / $2.50 cache write / $10 output per million: 500k plain + 400k cached + 100k
	// written + 50k output = $1.79 (the whole session's total, not one long request).
	writeLog(t, filepath.Join(codex, "2026", "12", "10", "rollout-2026-12-10T10-00-00-aaaa.jsonl"), now.Add(-time.Hour),
		codexContext("gpt-6.1-sol"), codexTokens("300000", "100000", "0", "10000"), codexNoInfo,
		codexTokens("1000000", "400000", "100000", "50000"))
	writeLog(t, filepath.Join(codex, "2026", "12", "11", "rollout-2026-12-11T10-00-00-bbbb.jsonl"), now.Add(-time.Hour),
		codexContext("local-llm"), codexTokens("2000", "0", "0", "100"))
	// Claude Code at $4 / $0.20 read / $5 write / $20 output per million: $26 + $2; the repeat is counted once.
	first := claudeEntry("msg_1", "req_1", "claude-opus-5-5", "1000000", "10000000", "2000000", "500000")
	writeLog(t, filepath.Join(claude, "-proj-a", "sess-one.jsonl"), now.Add(-time.Hour),
		claudeUser, first, first, claudeEntry("msg_2", "req_2", "claude-opus-5-5", "500000", "0", "0", "0"))
	// 1.2M input at $1 + 1M output at $2 per million = $3.20.
	writeLog(t, filepath.Join(claude, "-proj-b", "sess-two.jsonl"), now.Add(-time.Hour),
		claudeEntry("msg_3", "req_3", "house-model", "1200000", "0", "0", "1000000"))

	wantRows(t, statsRows(t, e),
		"Token use in the last 7 days",
		strings.TrimSpace(statsHeader),
		"Claude Code 2 3 14.70M 68% 1.500M $31.20",
		"Codex 2 3 1.00M 40% 0.050M $1.79 + unpriced",
		"Freehand 1 1 0.30M 0% 0.001M $1.00")
	wantRows(t, statsRows(t, e, "--by-model"),
		"Token use in the last 7 days",
		strings.TrimSpace(statsHeader),
		"Claude Code · claude-opus-5-5 1 2 13.50M 74% 0.500M $28.00",
		"Claude Code · house-model 1 1 1.20M 0% 1.000M $3.20",
		"Codex · gpt-6.1-sol 1 2 1.00M 40% 0.050M $1.79",
		"Freehand · gpt-6.1-sol 1 1 0.30M 0% 0.001M $1.00",
		"Codex · local-llm 1 1 0.00M 0% 0.000M $0.00 + unpriced")

	// The columns line up under the widest name.
	_, out, _ := e.run(t, "", "stats", "--by-model")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	col := strings.Index(lines[2], "13.50M")
	if col < 0 || strings.Index(lines[6], "0.00M") != col+1 || !strings.HasPrefix(lines[6], "Codex · local-llm ") {
		t.Fatalf("columns not aligned:\n%s", strings.Join(lines, "\n"))
	}
}

func TestStatsCommandCountsAClaudeCodeRepeatOnce(t *testing.T) {
	e := newEnv(t)
	_, claude := useStatsRoots(t)
	now := time.Now()
	entry := claudeEntry("msg_1", "req_1", "claude-opus-5-5", "100", "1000", "0", "10")
	writeLog(t, filepath.Join(claude, "-proj", "s.jsonl"), now.Add(-time.Hour),
		entry, entry, entry, claudeEntry("msg_1", "req_2", "claude-opus-5-5", "100", "1000", "0", "10"))
	rows := statsRows(t, e)
	if len(rows) != 3 || !strings.HasPrefix(rows[2], "Claude Code 1 2 0.00M 91% 0.000M $") {
		t.Fatalf("repeat counted again: %q", rows)
	}
}

func TestStatsCommandSkipsOldFilesAndBrokenLines(t *testing.T) {
	e := newEnv(t)
	codex, claude := useStatsRoots(t)
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	writeLog(t, filepath.Join(codex, "2026", "11", "rollout-old.jsonl"), old,
		codexContext("gpt-6.1-sol"), codexTokens("9000000", "0", "0", "0"))
	writeLog(t, filepath.Join(claude, "-proj", "old.jsonl"), old,
		claudeEntry("m_old", "r_old", "claude-opus-5-5", "9000000", "0", "0", "0"))
	wantRows(t, statsRows(t, e), "Token use in the last 7 days", "Nothing recorded in this period.")

	// Broken lines in between are skipped, including a cut-off line that still names token counts.
	writeLog(t, filepath.Join(codex, "2026", "12", "rollout-new.jsonl"), now.Add(-time.Hour),
		"{not json", codexContext("gpt-6.1-sol"), "\x00\xff\xfe garbage",
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":7777777`,
		codexTokens("1000000", "0", "0", "0"), "")
	writeLog(t, filepath.Join(claude, "-proj", "new.jsonl"), now.Add(-time.Hour),
		`{"type":"assistant","requestId":"r9","message":{"id":"m9","model":"claude-opus-5-5","usage":{"input_tokens":7777777`,
		"]]]", claudeEntry("m1", "r1", "claude-opus-5-5", "1000000", "0", "0", "0"))
	// Entries that are not logs at all are passed over.
	for _, d := range []string{filepath.Join(codex, "rollout-dir.jsonl"), filepath.Join(claude, "-proj", "dir.jsonl")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeLog(t, filepath.Join(claude, "loose.jsonl"), now, claudeEntry("m2", "r2", "claude-opus-5-5", "5000000", "0", "0", "0"))
	writeLog(t, filepath.Join(codex, "notes.jsonl"), now, codexContext("x"), codexTokens("5000000", "0", "0", "0"))

	wantRows(t, statsRows(t, e),
		"Token use in the last 7 days",
		strings.TrimSpace(statsHeader),
		"Claude Code 1 1 1.00M 0% 0.000M $4.00",
		"Codex 1 1 1.00M 0% 0.000M $2.00")
	wantRows(t, statsRows(t, e, "--days", "60"),
		"Token use in the last 60 days",
		strings.TrimSpace(statsHeader),
		"Claude Code 2 2 10.00M 0% 0.000M $40.00",
		"Codex 2 2 10.00M 0% 0.000M $20.00")
}

func TestStatsCommandWithoutLogRootsReportsNothing(t *testing.T) {
	e := newEnv(t)
	codexRootWas, claudeRootWas := codexRoot, claudeRoot
	t.Cleanup(func() { codexRoot, claudeRoot = codexRootWas, claudeRootWas })
	dir := t.TempDir()
	codexRoot, claudeRoot = filepath.Join(dir, "no-codex"), filepath.Join(dir, "no-claude")
	wantRows(t, statsRows(t, e), "Token use in the last 7 days", "Nothing recorded in this period.")
}

// TestStatsCommandNeverReadsTheRealLogsInTests guards the machine's own Codex
// and Claude Code logs: TestMain points the roots at empty temporary directories.
func TestStatsCommandNeverReadsTheRealLogsInTests(t *testing.T) {
	user, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	for _, root := range []string{codexRoot, claudeRoot} {
		if statsTestRoots == "" || !strings.HasPrefix(root, statsTestRoots+string(filepath.Separator)) {
			t.Fatalf("root %q is not under the test directory %q", root, statsTestRoots)
		}
		for _, real := range []string{filepath.Join(user, ".codex"), filepath.Join(user, ".claude")} {
			if strings.HasPrefix(strings.ToLower(root), strings.ToLower(real)) {
				t.Fatalf("root %q is the real %q", root, real)
			}
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("test root %q not an empty directory: %v %v", root, entries, err)
		}
	}
}
