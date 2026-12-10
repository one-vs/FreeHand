package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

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

// sessionUsage is the token use of the Freehand sessions used since since, by
// model.
func sessionUsage(since time.Time) map[string]*usage {
	by := map[string]*usage{}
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
		g := by[model]
		if g == nil {
			g = &usage{}
			by[model] = g
		}
		g.add(u)
	}
	return by
}

// usageReport lays the use out as a table: one row for Freehand, or one per model.
func usageReport(by map[string]*usage, byModel bool) []string {
	groups := map[string]*usage{}
	for model, u := range by {
		name := "Freehand"
		if byModel {
			name = "Freehand · " + orStr(model, "None")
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

// cmdStats is the token use of Freehand sessions over a period.
func (a *app) cmdStats(args *args) int {
	days := args.float("days")
	since := time.Now().Add(-time.Duration(days * float64(24*time.Hour)))
	by := sessionUsage(since)
	a.printf("Token use in the last %s days (Freehand sessions)", strconv.FormatFloat(days, 'g', -1, 64))
	if len(by) == 0 {
		a.printf("Nothing recorded in this period.")
		return 0
	}
	for _, line := range usageReport(by, args.flag("by_model")) {
		a.printf("%s", line)
	}
	return 0
}
