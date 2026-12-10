package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/one-vs/freehand-go/internal/calltrace"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// sessionArg is the session an ID prefix names or, without one, the latest
// session of this folder; "" (said why) when there is none.
func (a *app) sessionArg(id string) string {
	if id != "" {
		if d := session.Find(id); d != "" {
			return d
		}
		a.errorf("No single session matches '%s' (see `freehand sessions`).", id)
		return ""
	}
	if here := session.ForCwd(a.cwd, false); len(here) > 0 {
		return here[0].Path
	}
	a.errorf("No session here yet (pass a session ID).")
	return ""
}

// commas writes n with a comma between each group of three digits.
func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// cmdTrace shows what every model call of a session was sent and got back,
// from its call trace.
func (a *app) cmdTrace(args *args) int {
	d := a.sessionArg(args.str("id"))
	if d == "" {
		return 1
	}
	dir := calltrace.Dir(d)
	r, err := calltrace.Read(dir)
	if err != nil {
		a.errorf("Could not read the call trace of %s: %v", filepath.Base(d), err)
		return 1
	}
	if len(r.Requests) == 0 {
		a.errorf("%s has no call trace: no model call of it was recorded.", filepath.Base(d))
		return 1
	}
	ns := make([]int, 0, len(r.Requests))
	for n := range r.Requests {
		ns = append(ns, n)
	}
	sort.Ints(ns)
	if args.has("request") {
		n := args.int("request")
		if _, ok := r.Requests[n]; !ok {
			a.errorf("No request %d; this session has 1 to %d.", n, ns[len(ns)-1])
			return 1
		}
		body, err := r.Body(n)
		if err == nil {
			body, err = home.FormatJSON(body, false)
		}
		if err != nil {
			a.errorf("Request %d cannot be rebuilt: %v", n, err)
			return 1
		}
		if out := args.str("output"); out != "" {
			if err := os.WriteFile(out, body, 0o644); err != nil {
				a.errorf("%v", err)
				return 1
			}
			note := ""
			if !r.Check(n) {
				note = " (it does NOT match the recorded hash)"
			}
			a.printf("Request %d written to %s%s", n, out, note)
			return 0
		}
		_, _ = a.stdout.Write(body)
		return 0
	}
	if args.flag("verify") {
		var bad []string
		for _, n := range ns {
			if !r.Check(n) {
				bad = append(bad, strconv.Itoa(n))
			}
		}
		line := fmt.Sprintf("%d of %d requests rebuild exactly as sent", len(ns)-len(bad), len(ns))
		if len(bad) > 0 {
			line += "; these do not: " + strings.Join(bad, ", ")
		}
		a.printf("%s", line)
		if len(bad) > 0 {
			return 1
		}
		return 0
	}
	edits := map[int64][]gjson.Result{}
	count := 0
	for _, raw := range r.Edits {
		ev := gjson.ParseBytes(raw)
		edits[ev.Get("turn").Int()] = append(edits[ev.Get("turn").Int()], ev)
		count++
	}
	failed := 0
	for _, rs := range r.Responses {
		for _, x := range rs {
			if !gjson.GetBytes(x, "ok").Bool() {
				failed++
			}
		}
	}
	var size int64
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if info, err := e.Info(); err == nil && !e.IsDir() {
				size += info.Size()
			}
		}
	}
	a.printf("%s · %d requests (%d failed) · %d context edits · trace %.1f MB", filepath.Base(d), len(ns), failed, count,
		float64(size)/1e6)
	a.printf("%4s  %4s  %5s  %4s  outcome", "#", "turn", "items", "new")
	for _, n := range ns {
		rec := gjson.ParseBytes(r.Requests[n].Raw)
		turn := rec.Get("turn").Int()
		// An edit recorded in turn t is first sent with turn t + 1.
		for _, ev := range edits[turn-1] {
			a.printf("      edit (%s): %d items removed, %d written, %d in the transcript after it", ev.Get("when").String(),
				len(ev.Get("removed").Array()), len(ev.Get("added").Array()), len(ev.Get("after").Array()))
		}
		delete(edits, turn-1)
		what := "no outcome (cut short)"
		if outs := r.Responses[n]; len(outs) > 0 {
			o := gjson.ParseBytes(outs[len(outs)-1])
			switch {
			case o.Get("ok").Bool():
				what = fmt.Sprintf("ok · %s in, %s out", commas(o.Get("usage.input_tokens").Int()),
					commas(o.Get("usage.output_tokens").Int()))
			case (o.Get("status").Type == gjson.Number && o.Get("status").Int() != 0) ||
				(o.Get("status").Type == gjson.String && o.Get("status").Str != ""):
				what = "failed: " + o.Get("status").String()
			case o.Get("error_type").String() != "":
				what = "failed: " + o.Get("error_type").String()
			default:
				what = "failed: no answer"
			}
		}
		a.printf("%4d  %4d  %5d  %4d  %s", n, turn, rec.Get("items").Int(), len(rec.Get("add").Array()), what)
	}
	a.printf("freehand trace ID --request N prints a request exactly as sent; --verify checks them all.")
	return 0
}
