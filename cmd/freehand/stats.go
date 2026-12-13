package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// The local logs stats reads for comparison: Codex rollouts
// (<codexRoot>/**/rollout-*.jsonl) and Claude Code sessions
// (<claudeRoot>/*/*.jsonl). An empty root is not read.
var (
	codexRoot  = userPath(".codex", "sessions")
	claudeRoot = userPath(".claude", "projects")
)

// userPath is a path under the user's home directory, or "" when there is none.
func userPath(parts ...string) string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ""
	}
	return filepath.Join(append([]string{h}, parts...)...)
}

// Tools whose use stats reports.
const (
	toolFreehand   = "Freehand"
	toolCodex      = "Codex"
	toolClaudeCode = "Claude Code"
)

// usageKey groups use by tool and model.
type usageKey struct{ tool, model string }

// usage is the token use of a group of sessions.
type usage struct {
	sessions map[string]bool
	calls    int64
	input    int64 // all input tokens, cached included
	cached   int64
	output   int64
	cost     float64
	unpriced int64 // input tokens of sessions whose cost is not known
}

func (u *usage) add(o *usage) {
	if u.sessions == nil {
		u.sessions = map[string]bool{}
	}
	for s := range o.sessions {
		u.sessions[s] = true
	}
	u.calls += o.calls
	u.input += o.input
	u.cached += o.cached
	u.output += o.output
	u.cost += o.cost
	u.unpriced += o.unpriced
}

// addUsage adds u to the group of key in by.
func addUsage(by map[usageKey]*usage, key usageKey, u *usage) {
	g := by[key]
	if g == nil {
		g = &usage{}
		by[key] = g
	}
	g.add(u)
}

// estimate adds the cost of u's tokens (written of them cache writes) at the
// price the agent uses for model, or counts its input as unpriced.
func (u *usage) estimate(model string, written int64, oneRequest bool) {
	if model != "" {
		if c, ok := agent.EstimateCost(model, u.input, u.cached, written, u.output, oneRequest); ok {
			u.cost += c
			return
		}
	}
	u.unpriced += u.input
}

// sessionUsage is the token use of the Freehand sessions used since since, by
// model.
func sessionUsage(since time.Time) map[usageKey]*usage {
	by := map[usageKey]*usage{}
	for _, s := range session.All() {
		if s.Updated.Before(since) {
			continue
		}
		model := ""
		if raw, err := home.ReadFile(filepath.Join(s.Path, "config.json")); err == nil {
			model = gjson.GetBytes(raw, "model").String()
		}
		m := s.Meta
		u := &usage{sessions: map[string]bool{s.ID: true}, calls: m.Get("model_calls").Int(),
			input: m.Get("input_tokens").Int(), cached: m.Get("cached_tokens").Int(), output: m.Get("output_tokens").Int()}
		if ck := m.Get("cost_known"); ck.Exists() && !ck.Bool() {
			u.unpriced = u.input
		} else {
			u.cost = m.Get("cost_usd").Float()
		}
		addUsage(by, usageKey{toolFreehand, model}, u)
	}
	return by
}

// recentFile is a regular file modified at or after since.
func recentFile(d fs.DirEntry, since time.Time) bool {
	if !d.Type().IsRegular() {
		return false
	}
	info, err := d.Info()
	return err == nil && !info.ModTime().Before(since)
}

// jsonLines calls fn with each line of the file that contains one of marks and
// is valid JSON; other lines are skipped, and so is a file that cannot be read.
func jsonLines(path string, marks [][]byte, fn func(gjson.Result)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && containsAny(line, marks) && gjson.ValidBytes(line) {
			fn(gjson.ParseBytes(line))
		}
		if err != nil {
			return
		}
	}
}

func containsAny(b []byte, marks [][]byte) bool {
	for _, m := range marks {
		if bytes.Contains(b, m) {
			return true
		}
	}
	return false
}

// nonEmpty is a JSON object with at least one field.
func nonEmpty(r gjson.Result) bool {
	return r.IsObject() && len(r.Map()) > 0
}

var codexMarks = [][]byte{[]byte("turn_context"), []byte("token_count")}

// codexUsage adds the Codex rollouts under root modified since since: one
// session per file, under the model of its last turn context, with the use its
// last token count reports (cumulative; input includes cached) and one call per
// token count.
func codexUsage(root string, since time.Time, by map[usageKey]*usage) {
	if root == "" {
		return
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if ok, _ := filepath.Match("rollout-*.jsonl", d.Name()); !ok || !recentFile(d, since) {
			return nil
		}
		model, calls := "", int64(0)
		var total gjson.Result
		jsonLines(path, codexMarks, func(ev gjson.Result) {
			payload := ev.Get("payload")
			switch ev.Get("type").String() {
			case "turn_context":
				if m := payload.Get("model").String(); m != "" {
					model = m
				}
			case "event_msg":
				if payload.Get("type").String() != "token_count" || !nonEmpty(payload.Get("info")) {
					return
				}
				calls++
				if t := payload.Get("info.total_token_usage"); nonEmpty(t) {
					total = t
				}
			}
		})
		if !total.Exists() {
			return nil
		}
		u := &usage{sessions: map[string]bool{strings.TrimSuffix(d.Name(), ".jsonl"): true}, calls: calls,
			input: total.Get("input_tokens").Int(), cached: total.Get("cached_input_tokens").Int(),
			output: total.Get("output_tokens").Int()}
		u.estimate(model, total.Get("cache_write_input_tokens").Int(), false)
		addUsage(by, usageKey{toolCodex, model}, u)
		return nil
	})
}

var claudeMarks = [][]byte{[]byte(`"usage"`)}

// claudeCodeUsage adds the Claude Code sessions under root modified since since:
// one session per file, one call per assistant entry with usage, an entry
// repeated with the same message and request IDs counted once. Input is the
// uncached input plus cache reads and cache writes.
func claudeCodeUsage(root string, since time.Time, by map[usageKey]*usage) {
	if root == "" {
		return
	}
	projects, err := os.ReadDir(root)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		dir := filepath.Join(root, p.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".jsonl") || !recentFile(f, since) {
				continue
			}
			id := strings.TrimSuffix(f.Name(), ".jsonl")
			jsonLines(filepath.Join(dir, f.Name()), claudeMarks, func(ev gjson.Result) {
				msg := ev.Get("message")
				u := msg.Get("usage")
				if ev.Get("type").String() != "assistant" || !nonEmpty(u) {
					return
				}
				mid, rid := msg.Get("id").String(), ev.Get("requestId").String()
				if mid != "" || rid != "" {
					key := mid + "\x00" + rid
					if seen[key] {
						return
					}
					seen[key] = true
				}
				read, written := u.Get("cache_read_input_tokens").Int(), u.Get("cache_creation_input_tokens").Int()
				model := msg.Get("model").String()
				e := &usage{sessions: map[string]bool{id: true}, calls: 1,
					input: u.Get("input_tokens").Int() + read + written, cached: read, output: u.Get("output_tokens").Int()}
				e.estimate(model, written, true)
				addUsage(by, usageKey{toolClaudeCode, model}, e)
			})
		}
	}
}

// usageReport lays the use out as a table: one row per tool, or one per tool and
// model.
func usageReport(by map[usageKey]*usage, byModel bool) []string {
	groups := map[string]*usage{}
	for key, u := range by {
		name := key.tool
		if byModel {
			name = key.tool + " · " + orStr(key.model, "None")
		}
		g := groups[name]
		if g == nil {
			g = &usage{}
			groups[name] = g
		}
		g.add(u)
	}
	names := make([]string, 0, len(groups))
	width := 8
	for n := range groups {
		names = append(names, n)
		width = max(width, len([]rune(n)))
	}
	sort.Slice(names, func(i, j int) bool {
		if groups[names[i]].input != groups[names[j]].input {
			return groups[names[i]].input > groups[names[j]].input
		}
		return names[i] < names[j]
	})
	pad := func(s string) string { return s + strings.Repeat(" ", width-len([]rune(s))) }
	rows := []string{pad("") + "  sessions   calls     input  cached    output  est. cost at API prices"}
	for _, n := range names {
		g := groups[n]
		cached := "-"
		if g.input > 0 {
			cached = fmt.Sprintf("%.0f%%", 100*float64(g.cached)/float64(g.input))
		}
		cost := "$" + money(g.cost)
		if g.unpriced > 0 {
			cost += " + unpriced"
		}
		rows = append(rows, fmt.Sprintf("%s  %8d  %6d  %7.2fM  %6s  %7.3fM  %s", pad(n), len(g.sessions), g.calls,
			float64(g.input)/1e6, cached, float64(g.output)/1e6, cost))
	}
	return rows
}

// money is a dollar amount with two decimals and thousands separated by commas.
func money(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	whole, frac, _ := strings.Cut(s, ".")
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return s
	}
	return commas(n) + "." + frac
}

// cmdStats is the token use over a period of Freehand sessions and, for
// comparison, of Codex and Claude Code from their local logs.
func (a *app) cmdStats(args *args) int {
	days := args.float("days")
	since := time.Now().Add(-time.Duration(days * float64(24*time.Hour)))
	by := sessionUsage(since)
	codexUsage(codexRoot, since, by)
	claudeCodeUsage(claudeRoot, since, by)
	a.printf("Token use in the last %s days", strconv.FormatFloat(days, 'g', -1, 64))
	if len(by) == 0 {
		a.printf("Nothing recorded in this period.")
		return 0
	}
	for _, line := range usageReport(by, args.flag("by_model")) {
		a.printf("%s", line)
	}
	return 0
}
