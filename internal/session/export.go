package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/tidwall/gjson"

	"github.com/one-vs/freehand-go/internal/home"
)

// Journal reads log/journal.jsonl, skipping lines that are not JSON objects.
func Journal(d string) []gjson.Result {
	f, err := os.Open(filepath.Join(d, "log", "journal.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []gjson.Result
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<30)
	for sc.Scan() {
		line := sc.Bytes()
		if gjson.ValidBytes(line) {
			if r := gjson.ParseBytes(line); r.IsObject() {
				out = append(out, gjson.Parse(string(line)))
			}
		}
	}
	return out
}

// UserText is a message as the person wrote it: without the context block put
// before the first one.
func UserText(text string) string {
	if strings.HasPrefix(text, "<context>") {
		// the block ends with its own closing line; the tag can also appear
		// inside the instructions it carries or in the message
		if _, after, ok := strings.Cut(text, "\n</context>\n\n"); ok {
			text = after
		} else if _, after, ok := strings.Cut(text, "</context>"); ok {
			text = after
		} else {
			text = ""
		}
	}
	return strings.TrimSpace(text)
}

// UserMessage is a message the person sent, as the journal has it.
type UserMessage struct {
	Text   string
	Queued bool
	TS     float64
}

// UserMessages is the person's messages in order, with what rewinds took back removed.
func UserMessages(d string) []UserMessage {
	var out []UserMessage
	for _, ev := range Journal(d) {
		out = foldUser(out, ev)
	}
	return out
}

// foldUser is out after the journal record ev: a message of the person is
// added, a rewind takes messages back.
func foldUser(out []UserMessage, ev gjson.Result) []UserMessage {
	switch ev.Get("kind").String() {
	case "user":
		if ev.Get("context_only").Bool() {
			return out
		}
		return append(out, UserMessage{UserText(ev.Get("text").String()), ev.Get("queued").Bool(), ev.Get("ts").Float()})
	case "rewind":
		n := int(ev.Get("users").Int())
		var starts []int
		for i, m := range out {
			if !m.Queued {
				starts = append(starts, i)
			}
		}
		if n < len(starts) {
			out = out[:starts[n]]
		}
	}
	return out
}

// UserLog is UserMessages of one session kept up to date as its journal
// grows: each Read parses only the lines appended since the one before (the
// journal is only ever appended to). A journal that shrank or was replaced is
// read again from the start. Safe for concurrent use.
type UserLog struct {
	dir  string
	mu   sync.Mutex
	off  int64 // end of the last whole line read
	msgs []UserMessage
}

// NewUserLog follows the journal of session directory d.
func NewUserLog(d string) *UserLog { return &UserLog{dir: d} }

// Read is UserMessages(d) as of now; the caller may keep and change the slice.
func (u *UserLog) Read() []UserMessage {
	u.mu.Lock()
	defer u.mu.Unlock()
	f, err := os.Open(filepath.Join(u.dir, "log", "journal.jsonl"))
	if err != nil {
		u.off, u.msgs = 0, nil
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		u.off, u.msgs = 0, nil
		return nil
	}
	if u.off > 0 {
		var b [1]byte
		if st.Size() < u.off {
			u.off, u.msgs = 0, nil
		} else if _, err := f.ReadAt(b[:], u.off-1); err != nil || b[0] != '\n' {
			u.off, u.msgs = 0, nil // not the file read before
		}
	}
	if _, err := f.Seek(u.off, io.SeekStart); err != nil {
		u.off, u.msgs = 0, nil
		return nil
	}
	rest, err := io.ReadAll(io.LimitReader(f, st.Size()-u.off))
	if err != nil {
		return slices.Clone(u.msgs)
	}
	end := bytes.LastIndexByte(rest, '\n') + 1
	for _, line := range bytes.Split(rest[:end], []byte("\n")) {
		u.msgs = foldLine(u.msgs, line)
	}
	u.off += int64(end)
	out := slices.Clone(u.msgs)
	// an unfinished last line counts as UserMessages counts it, and is read again next time
	return foldLine(out, rest[end:])
}

// foldLine is foldUser for one journal line; a line that is not a JSON object is skipped.
func foldLine(out []UserMessage, line []byte) []UserMessage {
	line = bytes.TrimRight(line, "\r")
	if len(line) == 0 || !gjson.ValidBytes(line) {
		return out
	}
	r := gjson.ParseBytes(line)
	if !r.IsObject() {
		return out
	}
	return foldUser(out, r)
}

func toolArgs(raw string) map[string]any {
	var args map[string]any
	if json.Unmarshal([]byte(raw), &args) == nil && args != nil {
		return args
	}
	return map[string]any{"_truncated": raw}
}

func groupThousands(n int64) string {
	s := fmt.Sprint(n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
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

// ExportMarkdown is the whole session as Markdown, from its journal: every
// message, command, output and context edit, including what the model later
// removed from its own context.
func ExportMarkdown(d string, maxOutputLines int) string {
	if maxOutputLines <= 0 {
		maxOutputLines = 60
	}
	in, _ := ReadInfo(d)
	cfg := gjson.Parse("{}")
	if raw, err := home.ReadFile(filepath.Join(d, "config.json")); err == nil && gjson.ValidBytes(raw) {
		cfg = gjson.ParseBytes(raw)
	}
	title := in.Raw.Get("title").String()
	if title == "" {
		title = filepath.Base(d)
	}
	prov := cfg.Get("provider").String()
	if !cfg.Get("provider").Exists() {
		prov = "openai-responses"
	}
	model := "None"
	if m := cfg.Get("model"); m.Exists() && m.Type != gjson.Null {
		model = m.String()
	}
	out := []string{"# " + title, "", fmt.Sprintf("Freehand session `%s` · %s · %s %s · started %s",
		filepath.Base(d), in.Cwd, prov, model, in.Created), ""}
	const fence = "````"
	// a headless run's task is its first message; it goes from task.md to the model unjournaled
	if raw, err := os.ReadFile(filepath.Join(d, "task.md")); err == nil {
		if task := UserText(string(raw)); task != "" {
			out = append(out, "## You", "", task, "")
		}
	}
	open := false
	for _, ev := range Journal(d) {
		kind := ev.Get("kind").String()
		if open && (kind == "user" || kind == "assistant" || kind == "tool_call" || kind == "transcript_edit" || kind == "interrupt") {
			out = append(out, fence, "")
			open = false
		}
		switch {
		case kind == "user" && !ev.Get("context_only").Bool():
			h := "## You"
			if ev.Get("queued").Bool() {
				h += " (queued while the model worked)"
			}
			out = append(out, h, "", UserText(ev.Get("text").String()), "")
		case kind == "user":
			out = append(out, "## You (shared)", "", fence+"text", ev.Get("text").String(), fence, "")
		case kind == "assistant" && ev.Get("text").String() != "":
			out = append(out, "## Model", "", ev.Get("text").String(), "")
		case kind == "tool_call":
			args := toolArgs(ev.Get("args").String())
			switch ev.Get("tool").String() {
			case "bash":
				out = append(out, fence+"console", fmt.Sprintf("$ %v", orEmpty(args["command"])))
				open = true
			case "apply_patch":
				out = append(out, fence+"diff", strings.TrimSpace(fmt.Sprint(orEmpty(args["patch"]))), fence, "")
			case "finish":
				out = append(out, fmt.Sprintf("**Finished:** %v", orEmpty(args["summary"])), "")
			default:
				b, _ := json.Marshal(args)
				out = append(out, fmt.Sprintf("`%s` %s", ev.Get("tool").String(), b), "")
			}
		case kind == "tool_result" && ev.Get("tool").String() == "bash":
			if !open {
				out = append(out, fence+"console")
			}
			text := ""
			if b, err := ReadText(ev.Get("output").String()); err == nil {
				if _, rest, ok := strings.Cut(b, "\n"); ok {
					text = rest
				} else {
					text = b
				}
			}
			body := strings.Split(strings.TrimRight(text, "\n"), "\n")
			if text == "" || strings.TrimRight(text, "\n") == "" {
				body = nil
			}
			if len(body) > maxOutputLines {
				half := maxOutputLines / 2
				cut := append(append([]string{}, body[:half]...), fmt.Sprintf("… %d lines …", len(body)-maxOutputLines))
				body = append(cut, body[len(body)-half:]...)
			}
			status := fmt.Sprintf("exit %s", ev.Get("exit_code").Raw)
			if ev.Get("killed").Bool() {
				status = "killed (timeout)"
			}
			out = append(out, body...)
			out = append(out, fmt.Sprintf("[%s, %ss]", status, ev.Get("duration_s").Raw), fence, "")
			open = false
		case kind == "transcript_edit" && ev.Get("viewed").Exists() && truthy(ev.Get("viewed")):
			out = append(out, fmt.Sprintf("> ◉ The model viewed %d image(s)", len(ev.Get("viewed").Array())), "")
		case kind == "transcript_edit":
			who := "The model edited"
			if ev.Get("when").String() == "between turns" {
				who = "You edited"
			}
			out = append(out, fmt.Sprintf("> ↺ %s the context: %s → %s items", who,
				ev.Get("items_before").Raw, ev.Get("items_after").Raw), "")
		case kind == "interrupt":
			out = append(out, "> ⏹ interrupted", "")
		}
	}
	if open {
		out = append(out, fence, "")
	}
	m := in.Meta
	if m.Exists() && len(m.Map()) > 0 {
		cached := 0.0
		if in := m.Get("input_tokens").Float(); in != 0 {
			cached = 100 * m.Get("cached_tokens").Float() / in
		}
		cost := "cost unknown"
		if ck := m.Get("cost_known"); !ck.Exists() || ck.Bool() {
			cost = fmt.Sprintf("$%.2f at API prices", m.Get("cost_usd").Float())
		}
		out = append(out, "---", "", fmt.Sprintf("%d model calls · %d tool calls · input %s tokens (%.0f%% cached) · output %s · %s",
			m.Get("model_calls").Int(), m.Get("tool_calls").Int(), groupThousands(m.Get("input_tokens").Int()), cached,
			groupThousands(m.Get("output_tokens").Int()), cost), "")
	}
	return strings.Join(out, "\n")
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}
