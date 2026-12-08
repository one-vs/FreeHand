// Package export reads a session's history from its journal, for the resume
// replay and the HTML export.
//
// The journal records everything that happened, including what the model
// later cut from its own context. Attached images are stored in the session's
// images/ directory in the order they were sent; each user entry says how
// many it carried.
package export

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// MaxOutputLines is how many lines of a command's output the HTML shows.
const MaxOutputLines = 400

// OldTextCut is how many characters of a reply old journals kept.
const OldTextCut = 4000

// Entry is one thing in a session's history.
type Entry struct {
	// Kind: user, shared, assistant, reasoning, bash, apply_patch, view_image
	// (or another tool's name), finish, edit, compaction, compaction_failed,
	// interrupt, refusal, changes, rewind, step, turn_end.
	Kind    string
	Text    string
	Queued  bool
	Images  int
	Partial bool
	Stopped bool
	Summary string
	You     bool
	Users   int
	// Args is a tool call's arguments (an object).
	Args gjson.Result
	// Result is the tool_result event, when the call got one.
	Result *gjson.Result
	// Event is the journal event the entry came from.
	Event gjson.Result
}

// TS is the entry's timestamp as recorded, or a null result.
func (e Entry) TS() gjson.Result { return e.Event.Get("ts") }

var partialArg = regexp.MustCompile(`^\{"(\w+)": "`)

// asciiJSON is raw JSON in the default compact form with ", " and ": "
// separators and non-ASCII characters escaped, the way old journals cut it.
func asciiJSON(raw string) string {
	var buf bytes.Buffer
	if json.Compact(&buf, []byte(raw)) != nil {
		return raw
	}
	var b strings.Builder
	in, esc := false, false
	for _, c := range buf.String() {
		switch {
		case c > 0xFFFF:
			c -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xD800+(c>>10), 0xDC00+(c&0x3FF))
			continue
		case c > 0x7F:
			fmt.Fprintf(&b, `\u%04x`, c)
			continue
		}
		b.WriteRune(c)
		switch {
		case in && esc:
			esc = false
		case in && c == '\\':
			esc = true
		case c == '"':
			in = !in
		case !in && (c == ',' || c == ':'):
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func knownCalls(d string) map[string]string {
	out := map[string]string{}
	for _, it := range session.TranscriptItems(d) {
		if it.Get("role").String() == "assistant" && it.Get("content").IsArray() {
			var text strings.Builder
			for _, c := range it.Get("content").Array() {
				if c.IsObject() {
					text.WriteString(c.Get("text").String())
				}
			}
			if r := []rune(text.String()); len(r) > OldTextCut {
				out["text:"+string(r[:OldTextCut])] = text.String()
			}
		}
		if a := it.Get("arguments"); a.Type == gjson.String && gjson.Valid(a.Str) && gjson.Parse(a.Str).IsObject() {
			key := asciiJSON(a.Str)
			if len(key) > 3000 {
				key = key[:3000]
			}
			out[key] = a.Str
		}
	}
	return out
}

// args is a tool call's arguments from the journal. Old journals kept only the
// first 3000 characters of their JSON; such a call is found whole in
// transcript.json when it is still there, otherwise its first string value is
// read as far as it goes ("_partial").
func args(raw string, known map[string]string) gjson.Result {
	if raw == "" {
		raw = "{}"
	}
	if gjson.Valid(raw) {
		if r := gjson.Parse(raw); r.IsObject() {
			return r
		}
		return gjson.Parse("{}")
	}
	if whole, ok := known[raw]; ok {
		return gjson.Parse(whole)
	}
	if m := partialArg.FindStringSubmatch(raw); m != nil {
		body := raw[len(m[0]):]
		for cut := range 8 {
			if cut > len(body) {
				break
			}
			var s string
			if json.Unmarshal([]byte(`"`+body[:len(body)-cut]+`"`), &s) == nil {
				k, _ := json.Marshal(m[1])
				v, _ := json.Marshal(s)
				return gjson.Parse(`{` + string(k) + `:` + string(v) + `,"_partial":true}`)
			}
		}
	}
	v, _ := json.Marshal(raw)
	return gjson.Parse(`{"_truncated":` + string(v) + `}`)
}

// Timeline is the session's history. A rewind takes back everything from the
// message it went back before.
func Timeline(d string) []Entry {
	var out []Entry
	for _, e := range timeline(d) {
		if e.Kind != "rewind" {
			out = append(out, e)
			continue
		}
		var starts []int
		for i, x := range out {
			if x.Kind == "user" && !x.Queued {
				starts = append(starts, i)
			}
		}
		if e.Users < len(starts) {
			out = out[:starts[e.Users]]
		}
	}
	return out
}

func timeline(d string) []Entry {
	var out []Entry
	var pending *Entry
	known := knownCalls(d)
	for _, ev := range session.Journal(d) {
		kind := ev.Get("kind").String()
		if pending != nil && (kind == "user" || kind == "interrupt" || kind == "assistant" || kind == "rewind") {
			// a tool call that never got a result
			pending.Stopped = kind == "interrupt"
			out = append(out, *pending)
			pending = nil
		}
		switch kind {
		case "user":
			text := ev.Get("text").String()
			if ev.Get("context_only").Bool() {
				out = append(out, Entry{Kind: "shared", Text: text, Event: ev})
			} else {
				out = append(out, Entry{Kind: "user", Text: session.UserText(text), Queued: ev.Get("queued").Bool(),
					Images: int(ev.Get("images").Int()), Event: ev})
			}
		case "assistant":
			text := ev.Get("text").String()
			cut := len([]rune(text)) == OldTextCut
			whole := ""
			if cut {
				whole = known["text:"+text]
			}
			e := Entry{Kind: "assistant", Text: text, Partial: cut && whole == "", Event: ev}
			if whole != "" {
				e.Text = whole
			}
			out = append(out, e)
		case "tool_call":
			if pending != nil {
				out = append(out, *pending)
			}
			a := args(ev.Get("args").String(), known)
			if ev.Get("tool").String() == "finish" {
				pending = nil
				out = append(out, Entry{Kind: "finish", Summary: a.Get("summary").String(),
					Partial: a.Get("_partial").Bool(), Event: ev})
			} else {
				pending = &Entry{Kind: ev.Get("tool").String(), Args: a, Event: ev}
			}
		case "tool_result":
			if pending != nil && pending.Kind == ev.Get("tool").String() {
				r := ev
				pending.Result = &r
				out = append(out, *pending)
				pending = nil
			}
		case "transcript_edit":
			out = append(out, Entry{Kind: "edit", You: ev.Get("when").String() == "between turns", Event: ev})
		case "compaction", "compaction_failed", "interrupt", "changes", "refusal", "model_call":
			k := kind
			if kind == "model_call" {
				k = "step"
			}
			out = append(out, Entry{Kind: k, Event: ev})
		case "reasoning":
			out = append(out, Entry{Kind: "reasoning", Text: ev.Get("text").String(), Event: ev})
		case "rewind":
			out = append(out, Entry{Kind: "rewind", Users: int(ev.Get("users").Int()), Event: ev})
		case "turn_end":
			out = append(out, Entry{Kind: "turn_end", Summary: ev.Get("summary").String(), Event: ev})
		}
	}
	if pending != nil {
		out = append(out, *pending)
	}
	return out
}

// BashOutput is a command's full output from its output file, without the
// "$ command" line the file starts with.
func BashOutput(e Entry) string {
	if e.Result == nil {
		return ""
	}
	data, err := os.ReadFile(e.Result.Get("output").String())
	if err != nil || e.Result.Get("output").String() == "" {
		return ""
	}
	text := strings.ToValidUTF8(string(data), "�")
	if c := e.Args.Get("command"); c.Type == gjson.String {
		if prefix := "$ " + c.Str + "\n"; strings.HasPrefix(text, prefix) {
			return text[len(prefix):]
		}
	}
	if _, after, ok := strings.Cut(text, "\n"); ok {
		return after
	}
	return text
}

// StoredImages is the session's stored images in the order they were sent.
func StoredImages(d string) []string {
	entries, err := os.ReadDir(filepath.Join(d, "images"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		out = append(out, filepath.Join(d, "images", e.Name()))
	}
	sort.Strings(out)
	return out
}

// ImageMime is the supported image type of data, or "".
func ImageMime(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// StoreImage keeps data as the session's next numbered image.
func StoreImage(d string, data []byte) (string, error) {
	folder := filepath.Join(d, "images")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}[ImageMime(data)]
	if ext == "" {
		ext = ".bin"
	}
	number := 0
	entries, _ := os.ReadDir(folder)
	for _, e := range entries {
		stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if n, err := strconv.Atoi(stem); err == nil && n > number && strings.Trim(stem, "0123456789") == "" {
			number = n
		}
	}
	number++
	for {
		path := filepath.Join(folder, fmt.Sprintf("%04d%s", number, ext))
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) { // another writer may have chosen this number meanwhile
			number++
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return path, err
	}
}
