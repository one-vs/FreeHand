package control

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// entry is one step of a session's timeline as the journal has it.
type entry struct {
	kind    string
	ev      gjson.Result
	args    map[string]any
	result  gjson.Result // tool_result, when a tool call has one
	stopped bool
}

// timeline reads the journal into its steps; a rewind takes back everything
// from the message it went back before.
func timeline(dir string) []entry {
	var out []entry
	var pending *entry
	flush := func(stopped bool) {
		if pending != nil {
			pending.stopped = stopped
			out = append(out, *pending)
			pending = nil
		}
	}
	for _, ev := range session.Journal(dir) {
		kind := ev.Get("kind").String()
		switch kind {
		case "user", "interrupt", "assistant", "rewind":
			flush(kind == "interrupt")
		}
		switch kind {
		case "user", "assistant", "reasoning", "interrupt", "changes", "refusal", "turn_end", "transcript_edit",
			"compaction", "compaction_failed":
			out = append(out, entry{kind: kind, ev: ev})
		case "rewind":
			n := int(ev.Get("users").Int())
			starts := []int{}
			for i, e := range out {
				if e.kind == "user" && !e.ev.Get("queued").Bool() && !e.ev.Get("context_only").Bool() {
					starts = append(starts, i)
				}
			}
			if n < len(starts) {
				out = out[:starts[n]]
			}
		case "tool_call":
			flush(false)
			args := map[string]any{}
			raw := ev.Get("args").String()
			if json.Unmarshal([]byte(raw), &args) != nil {
				args = map[string]any{"_truncated": raw}
			}
			if ev.Get("tool").String() == "finish" {
				out = append(out, entry{kind: "finish", ev: ev, args: args})
				continue
			}
			pending = &entry{kind: ev.Get("tool").String(), ev: ev, args: args}
		case "tool_result":
			if pending != nil && pending.kind == ev.Get("tool").String() {
				pending.result = ev
				flush(false)
			}
		}
	}
	flush(false)
	return out
}

// bashOutput is a command's full output from its output file, without the
// "$ command" line the file starts with.
func bashOutput(e entry) string {
	raw, err := os.ReadFile(e.result.Get("output").String())
	if err != nil {
		return ""
	}
	text := strings.ToValidUTF8(string(raw), "�")
	if command, ok := e.args["command"].(string); ok && strings.HasPrefix(text, "$ "+command+"\n") {
		return text[len("$ "+command+"\n"):]
	}
	if _, after, ok := strings.Cut(text, "\n"); ok {
		return after
	}
	return text
}

func ts(ev gjson.Result) any { return value(ev.Get("ts")) }

// History is the session so far as the events an interface shows, read from its
// journal. "at" is when each happened.
func History(dir string) []Event {
	out := []Event{}
	asked := 0
	// the images sent with each message, kept in order: matched to the messages by when they were sent
	var stored []string
	if entries, err := os.ReadDir(filepath.Join(dir, "images")); err == nil {
		for _, e := range entries {
			stored = append(stored, e.Name())
		}
		sort.Strings(stored)
	}
	pictures := map[string][]string{}
	for _, ev := range session.Journal(dir) {
		if ev.Get("kind").String() == "user" && ev.Get("images").Int() > 0 {
			var names []string
			for k := int64(0); k < ev.Get("images").Int() && len(stored) > 0; k++ {
				names = append(names, stored[0])
				stored = stored[1:]
			}
			pictures[ev.Get("ts").Raw] = names
		}
	}
	for _, e := range timeline(dir) {
		ev := e.ev
		switch e.kind {
		case "user":
			if ev.Get("context_only").Bool() {
				out = append(out, Event{"type": "shared", "text": clip(ev.Get("text").String(), OutputMax)})
				continue
			}
			pics := pictures[ev.Get("ts").Raw]
			if pics == nil {
				pics = []string{}
			}
			queued := ev.Get("queued").Bool()
			item := Event{"type": "user", "text": session.UserText(ev.Get("text").String()), "queued": queued,
				"images": ev.Get("images").Int(), "at": ts(ev), "pictures": pics}
			if !queued {
				item["n"] = asked
				asked++
			}
			out = append(out, item)
		case "assistant":
			out = append(out, Event{"type": "assistant", "text": ev.Get("text").String(), "at": ts(ev)})
		case "reasoning":
			out = append(out, Event{"type": "thought", "text": ev.Get("text").String(), "at": ts(ev)})
		case "finish":
			summary, _ := e.args["summary"].(string)
			out = append(out, Event{"type": "finish", "summary": summary, "at": ts(ev)})
		case "transcript_edit":
			if v := ev.Get("viewed"); v.Exists() && v.Type != gjson.Null && v.Type != gjson.False {
				out = append(out, Event{"type": "context_edit", "viewed": true, "note": viewedNote(v)})
				continue
			}
			out = append(out, Event{"type": "context_edit", "you": ev.Get("when").String() == "between turns",
				"note": editNote(ev), "tokens_before": value(ev.Get("tokens_before")),
				"tokens_after": value(ev.Get("tokens_after_est"))})
		case "compaction", "compaction_failed":
			out = append(out, Event{"type": "compaction", "note": compactionNote(ev)})
		case "interrupt":
			if n := len(out); n > 0 && out[n-1].Type() == "assistant" {
				out[n-1]["cut"] = true // what the model was writing when it was stopped
			}
			out = append(out, Event{"type": "interrupt", "at": ts(ev)})
		case "refusal":
			out = append(out, Event{"type": "turn_end", "status": "stopped_refusal", "summary": ""})
		case "turn_end":
			out = append(out, Event{"type": "turn_end", "status": ev.Get("status").String(),
				"summary": ev.Get("summary").String(), "at": ts(ev)})
		case "changes":
			out = append(out, Event{"type": "changes", "files": value(ev.Get("files")), "commit": value(ev.Get("commit")),
				"to": value(ev.Get("to"))})
		case "bash", "apply_patch", "view_image":
			args := e.args
			if t, ok := args["_truncated"]; ok {
				args = map[string]any{"command": t}
			}
			r := e.result
			done := r.Exists()
			item := Event{"type": "tool", "name": e.kind, "args": args, "done": done, "ok": true, "status": "",
				"at": value(r.Get("ts"))}
			switch {
			case e.kind == "bash" && done:
				took := fmt.Sprintf("%.1fs", r.Get("duration_s").Float())
				ok := r.Get("exit_code").Int() == 0 && !r.Get("killed").Bool()
				status := took
				switch {
				case r.Get("killed").Bool():
					status = "killed after " + took
				case !ok:
					status = fmt.Sprintf("exit %d · %s", r.Get("exit_code").Int(), took)
				}
				item["output"] = clip(strings.TrimRight(bashOutput(e), "\n"), OutputMax)
				item["ok"], item["status"] = ok, status
			case !done:
				item["ok"] = false
				item["status"] = "no result"
				if e.stopped {
					item["status"] = "stopped"
				}
			}
			out = append(out, item)
		}
	}
	return out
}
