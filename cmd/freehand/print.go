package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/usercommands"
	"github.com/one-vs/freehand-go/internal/workspace"
	"github.com/tidwall/gjson"
)

// jsonSchema is the version of the events `-p --json` prints; raised when an
// event changes its meaning or loses a field.
const jsonSchema = 1

const untrustedHeadless = "This folder is not trusted, so its AGENTS.md and project skills are left out. To load " +
	"them, run `freehand` here once and trust the folder."

// overridesOf is the command line's settings for a session, in config order.
func overridesOf(args *args) *config.Doc {
	d := config.NewDoc()
	for _, kv := range [][2]string{{"model", "session_model"}, {"reasoning_effort", "session_effort"},
		{"provider", "provider"}, {"api_base", "api_base"}, {"api_key_env", "api_key_env"}} {
		if v := args.str(kv[1]); v != "" {
			_ = d.Set(kv[0], v)
		}
	}
	return d
}

// bound are the overrides a resumed session ignores: its transcript is in its
// provider's format.
var bound = []string{"provider", "api_base", "api_key_env"}

func splitBound(o *config.Doc) (kept *config.Doc, flags []string) {
	kept = config.NewDoc()
	for _, k := range o.Keys() {
		if contains(bound, k) {
			flags = append(flags, "--"+strings.ReplaceAll(k, "_", "-"))
			continue
		}
		_ = kept.SetRaw(k, []byte(o.Get(k).Raw))
	}
	return kept, flags
}

func (a *app) runRoot(args *args, first string) int {
	overrides := overridesOf(args)
	if args.str("provider") == config.ProviderChat && (args.str("api_base") == "" || args.str("session_model") == "") {
		a.errorf("--provider openai-chat needs --api-base and --model (for example --api-base https://openrouter.ai/api/v1 " +
			"--model <model id> --api-key-env OPENROUTER_API_KEY).")
		return 2
	}
	if e := args.str("session_effort"); e != "" && !(args.flag("cont") || args.has("resume")) {
		probeOver, _ := config.ParseDoc(overrides.Bytes())
		probeOver.Delete("reasoning_effort")
		probe, err := session.NewConfig(a.cwd, false, probeOver)
		if err == nil {
			offered := session.ModelEfforts(probe, "")
			if !contains(offered, e) {
				model := probe.Get("model").String()
				if len(offered) > 0 {
					a.errorf("%s takes the reasoning effort %s.", model, strings.Join(offered, ", "))
				} else {
					a.errorf("The reasoning effort of %s cannot be set.", model)
				}
				return 2
			}
		}
	}
	probe, _ := session.NewConfig(a.cwd, !args.has("task"), overrides)
	kind, err := workspaceKind(args.str("workspace"), workspaceConfig(probe))
	if err != nil {
		a.errorf("%v", err)
		return 2
	}
	if kind == workspace.KindVG {
		if !args.has("task") || args.flag("cont") || args.has("resume") {
			a.errorf("The vg workspace hands the draft in when a headless run ends: start a new run with -p TASK " +
				"(not interactive, not -c or --resume), or use freehand swarm --workspace vg.")
			return 2
		}
		a.vg = &vgRun{}
	}
	if args.has("task") {
		return a.runPrint(args.str("task"), overrides, args.flag("json"), args.flag("cont"), args.has("resume"),
			args.str("resume"), args.flag("fork"))
	}
	return a.runInteractive(args, overrides, first)
}

// runPrint is a headless run: one task, activity on stderr, the model's final
// reply on stdout. With cont or resume the task is the next message of an
// earlier session (of a copy of it with fork); `-` reads it from standard input.
func (a *app) runPrint(task string, overrides *config.Doc, asJSON, cont, resumeGiven bool, resume string, fork bool) int {
	if strings.TrimSpace(task) == "-" {
		b, _ := io.ReadAll(a.in)
		task = string(b)
	}
	if strings.TrimSpace(task) == "" {
		a.errorf("No task: give it after -p, or use `-p -` and write it to standard input.")
		return 2
	}
	var d string
	if resume != "" {
		if d = session.Find(resume); d == "" {
			a.errorf("No single session matches '%s' (see `freehand sessions --all`).", resume)
			return 2
		}
	} else if cont || resumeGiven {
		if found := session.ForCwd(a.cwd, false); len(found) > 0 {
			d = found[0].Path
		} else {
			a.errorf("No earlier session in this directory; starting a new one.")
		}
	}
	if d != "" && fork {
		before := filepath.Base(d)
		nd, err := session.Fork(d, nil, nil, -1)
		if err != nil {
			a.errorf("%v", err)
			return 1
		}
		d = nd
		a.errorf("Forked %s into %s.", before, filepath.Base(d))
	}
	var jsonOut io.Writer
	if asJSON {
		jsonOut = a.stdout
	}
	var rc int
	var summary string
	if d != "" {
		kept, flags := splitBound(overrides)
		if len(flags) > 0 {
			a.errorf("Ignored for a resumed session: %s.", strings.Join(flags, ", "))
		}
		rc, summary = a.runHeadless(d, jsonOut, strings.TrimSpace(task), kept)
	} else {
		trusted, _ := session.Trust(a.cwd)
		if !trusted && (len(session.FindProjectFiles(a.cwd)) > 0 ||
			len(session.Skills(a.cwd, true)) != len(session.Skills(a.cwd, false))) {
			a.errorf("%s", untrustedHeadless)
		}
		var err error
		d, err = session.Create(a.cwd, session.CreateOptions{Overrides: overrides})
		if err != nil {
			a.errorf("%v", err)
			return 1
		}
		cfg, _, err := config.LoadSessionConfig(filepath.Join(d, "config.json"))
		problem := ""
		if err != nil {
			problem = err.Error()
		} else {
			problem = session.CredentialsProblem(cfg)
		}
		if problem != "" {
			_ = session.Remove(d)
			a.errorf("%s", problem)
			if asJSON {
				emitJSON(a.stdout, map[string]any{"type": "result", "status": "error", "summary": problem},
					"type", "status", "summary")
			}
			return 2
		}
		t := strings.TrimSpace(task)
		if exp, ok := usercommands.Expand(a.cwd, t, trusted, replCommandNames()); ok {
			t = exp
		}
		if a.vg != nil {
			ctx, stop := a.interruptContext()
			leased, rc, ok := a.openVGRun(ctx, d, t)
			stop()
			if !ok {
				_ = session.Remove(d)
				return rc
			}
			defer a.vgClose()
			if leased != "" {
				t += "\n\nThe Virtual Git task:\n" + leased
			}
		}
		block := session.ContextBlock(a.cwd, 0, trusted, nil)
		if err := os.WriteFile(filepath.Join(d, "task.md"), []byte(block+t+"\n"), 0o644); err != nil {
			a.errorf("%v", err)
			return 1
		}
		rc, summary = a.runHeadless(d, jsonOut, "", nil)
	}
	if summary != "" {
		if rc == 0 {
			fmt.Fprintln(a.stdout, summary)
		} else {
			fmt.Fprintln(a.stderr, summary)
		}
	}
	return rc
}

// interruptContext is cancelled by Ctrl-C.
func (a *app) interruptContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	if a.interrupts == nil {
		return ctx, cancel
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-a.interrupts:
			cancel()
		case <-done:
		}
	}()
	return ctx, func() { close(done); cancel() }
}

func metaOf(ag *agent.Agent) gjson.Result { return gjson.ParseBytes(ag.Meta()) }

// runHeadless runs a session without the interface. A new one works on its
// task.md; with message an earlier one gets that as its next message (overrides:
// the model and effort for this run) and ends when the model replies.
func (a *app) runHeadless(d string, jsonOut io.Writer, message string, overrides *config.Doc) (int, string) {
	ag, err := agent.New(d)
	if err != nil {
		a.errorf("%v", err)
		return 1, ""
	}
	var events *jsonEvents
	var r *renderer
	if jsonOut != nil {
		events = &jsonEvents{out: jsonOut}
		ag.Observer = events.observe
		events.emit(map[string]any{"type": "session", "schema": jsonSchema, "id": filepath.Base(d), "path": d,
			"version": Version, "resumed": message != ""}, "type", "schema", "id", "path", "version", "resumed")
	} else {
		r = &renderer{w: a.stderr}
		ag.Observer = r.observe
	}
	a.attachHooks(ag, d)
	defer ag.Close()
	ctx, stop := a.interruptContext()
	defer stop()
	var status, summary string
	var rc int
	if message == "" && a.vg != nil && a.vg.ws != nil {
		ag.WorkspaceNote = a.vg.ws.Note()
	}
	if message == "" {
		rc, err = ag.Run(ctx)
		m := metaOf(ag)
		status, summary = m.Get("status").String(), m.Get("finish_summary").String()
		if err == nil && a.vg != nil && a.vg.ws != nil {
			status, summary, err = workspace.HandIn(ctx, a.vg.ws, a.vg.h, ag, a.vg.h.Title, a.vg.max)
			if status == workspace.StatusChecksFailed || status == workspace.StatusStaleLease || status == agent.StatusError {
				rc = 1
			}
		}
	} else {
		if _, err = ag.Start(); err == nil {
			if overrides != nil {
				_ = ag.Config().Update(overrides)
			}
			if problem := session.CredentialsProblem(ag.Config()); problem != "" {
				fmt.Fprintln(a.stderr, problem)
				if events != nil {
					events.emit(map[string]any{"type": "result", "status": "error", "summary": problem, "session": d},
						"type", "status", "summary", "session")
				}
				return 2, ""
			}
			trusted := ag.Config().Get("project_instructions").Type != gjson.False
			if exp, ok := usercommands.Expand(workdirOf(ag, a.cwd), message, trusted, replCommandNames()); ok {
				message = exp
			}
			status, summary, err = ag.Submit(ctx, message, nil)
			rc = 0
			if status == agent.StatusError || status == agent.StatusUsageLimit {
				rc = 1
			}
		}
	}
	if errors.Is(err, context.Canceled) || (err != nil && ctx.Err() != nil) {
		if r != nil {
			r.endLine()
		}
		_ = ag.Interrupted()
		_ = ag.Finish("interrupted", "interrupted by the user")
		return 130, ""
	}
	if err != nil {
		if r != nil {
			r.endLine()
		}
		a.errorf("error: %v", err)
		if events != nil {
			events.emit(map[string]any{"type": "result", "status": "error", "summary": err.Error(), "session": d},
				"type", "status", "summary", "session")
		}
		return 1, ""
	}
	m := metaOf(ag)
	if events != nil {
		usage := map[string]any{}
		keys := []string{"model_calls", "tool_calls", "input_tokens", "cached_tokens", "cache_write_tokens",
			"output_tokens", "cost_usd"}
		for _, k := range keys {
			usage[k] = rawOrNull(m.Get(k))
		}
		var sum any = summary
		if !m.Get("finish_summary").Exists() && message == "" {
			sum = nil
		}
		events.emit(map[string]any{"type": "result", "status": status, "summary": sum, "session": d,
			"model": rawOrNull(ag.Config().Get("model")), "usage": ordered{usage, keys}},
			"type", "status", "summary", "session", "model", "usage")
		return rc, ""
	}
	r.endLine()
	fmt.Fprintf(a.stderr, "%s · %s · session %s\n", statusText(ag), status, d)
	return rc, summary
}

func workdirOf(ag *agent.Agent, cwd string) string {
	if w := ag.Config().Get("workdir").String(); w != "" {
		return w
	}
	return cwd
}

func rawOrNull(r gjson.Result) json.RawMessage {
	if !r.Exists() {
		return json.RawMessage("null")
	}
	return json.RawMessage(r.Raw)
}

// ---- JSON events ------------------------------------------------------------------------------------------- //

type ordered struct {
	m    map[string]any
	keys []string
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		vb, err := marshalNoEscape(o.m[k])
		if err != nil {
			return nil, err
		}
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// pySpaced lays out compact JSON with ", " and ": " separators, one line.
func pySpaced(raw []byte) []byte {
	var c bytes.Buffer
	if json.Compact(&c, raw) != nil {
		return raw
	}
	var out bytes.Buffer
	in := false
	esc := false
	for _, ch := range c.Bytes() {
		out.WriteByte(ch)
		switch {
		case esc:
			esc = false
		case in && ch == '\\':
			esc = true
		case ch == '"':
			in = !in
		case !in && (ch == ',' || ch == ':'):
			out.WriteByte(' ')
		}
	}
	return out.Bytes()
}

func emitJSON(w io.Writer, m map[string]any, keys ...string) {
	raw, err := ordered{m, keys}.MarshalJSON()
	if err != nil {
		return
	}
	_, _ = w.Write(append(pySpaced(raw), '\n'))
}

// jsonEvents prints `-p --json` events, one JSON object per line.
type jsonEvents struct{ out io.Writer }

func (j *jsonEvents) emit(m map[string]any, keys ...string) { emitJSON(j.out, m, keys...) }

// emitData prints {"type": kind, ...data}.
func (j *jsonEvents) emitData(kind string, data json.RawMessage) {
	d := config.NewDoc()
	_ = d.Set("type", kind)
	gjson.ParseBytes(data).ForEach(func(k, v gjson.Result) bool {
		if k.String() != "type" {
			_ = d.SetRaw(k.String(), []byte(v.Raw))
		}
		return true
	})
	_, _ = j.out.Write(append(pySpaced(d.Bytes()), '\n'))
}

var streamNames = map[string]string{"response.output_text.delta": "text",
	"response.reasoning_summary_text.delta": "reasoning"}

func (j *jsonEvents) observe(ev agent.Event) {
	data := gjson.ParseBytes(ev.Data)
	switch ev.Kind {
	case "stream":
		if name := streamNames[data.Get("event").String()]; name != "" {
			j.emit(map[string]any{"type": name, "delta": data.Get("data.delta").String()}, "type", "delta")
		}
	case "model_call":
		j.emit(map[string]any{"type": "model_call", "turn": rawOrNull(data.Get("turn"))}, "type", "turn")
	case "tool_start":
		j.emit(map[string]any{"type": "tool_start", "name": data.Get("name").String(), "args": rawOrNull(data.Get("args"))},
			"type", "name", "args")
	case "tool_end":
		j.emit(map[string]any{"type": "tool_end", "name": data.Get("name").String(), "result": data.Get("result").String()},
			"type", "name", "result")
	case "transcript_edit":
		j.emitData("context_edit", ev.Data)
	case "retry", "transport_fallback", "compaction_start", "compaction", "compaction_failed":
		j.emitData(ev.Kind, ev.Data)
	}
}

// ---- the activity on stderr --------------------------------------------------------------------------------- //

// renderer writes what the agent does as plain lines.
type renderer struct {
	w        io.Writer
	midLine  bool
	streamed bool // reply text was written in this turn
}

func (r *renderer) endLine() {
	if r.midLine {
		fmt.Fprintln(r.w)
		r.midLine = false
	}
}

func firstLines(s string, n int) []string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = append(lines[:n], fmt.Sprintf("… %d more lines", len(lines)-n))
	}
	return lines
}

func (r *renderer) observe(ev agent.Event) {
	data := gjson.ParseBytes(ev.Data)
	switch ev.Kind {
	case "stream":
		if data.Get("event").String() == "response.output_text.delta" {
			d := data.Get("data.delta").String()
			fmt.Fprint(r.w, d)
			r.midLine = !strings.HasSuffix(d, "\n") && (d != "" || r.midLine)
			r.streamed = true
		}
	case "tool_start":
		r.endLine()
		cmd := data.Get("args.command").String()
		if cmd == "" {
			cmd = data.Get("args").Raw
		}
		fmt.Fprintf(r.w, "$ %s\n", firstLines(cmd, 1)[0])
	case "tool_end":
		r.endLine()
		for _, l := range firstLines(data.Get("result").String(), 6) {
			fmt.Fprintf(r.w, "  %s\n", l)
		}
	case "retry":
		r.endLine()
		fmt.Fprintf(r.w, "retrying: %s\n", data.Get("reason").String())
	case "transport_fallback":
		r.endLine()
		fmt.Fprintf(r.w, "%s\n", data.Get("message").String())
	case "transcript_edit":
		r.endLine()
		who := "The model edited"
		if data.Get("when").String() == "between turns" {
			who = "You edited"
		}
		fmt.Fprintf(r.w, "↺ %s the context: %d → %d items\n", who, data.Get("before").Int(), data.Get("after").Int())
	case "compaction_start":
		r.endLine()
		fmt.Fprintln(r.w, "Compacting the conversation…")
	}
}

func kfmt(n float64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", n/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fk", n/1e3)
	}
	return fmt.Sprintf("%.0f", n)
}

// statusText is one line on what the session used.
func statusText(ag *agent.Agent) string {
	m := metaOf(ag)
	parts := []string{fmt.Sprintf("%d model calls", m.Get("model_calls").Int()),
		fmt.Sprintf("%s in · %s out", kfmt(m.Get("input_tokens").Float()), kfmt(m.Get("output_tokens").Float()))}
	if ck := m.Get("cost_known"); !ck.Exists() || ck.Bool() {
		parts = append(parts, fmt.Sprintf("$%.2f", m.Get("cost_usd").Float()))
	}
	return strings.Join(parts, " · ")
}
