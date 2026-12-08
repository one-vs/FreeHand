package control

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"

	"github.com/one-vs/freehand-go/internal/agent"
)

// OutputMax is how many characters of a command's output an interface gets;
// the whole is in the session.
const OutputMax = 20000

// tailEvery is how often a running command's output file is read.
const tailEvery = 200 * time.Millisecond

// observe turns the agent's events into the interface's; it runs on the turn
// goroutine.
func (s *Session) observe(ev agent.Event) {
	d := gjson.ParseBytes(ev.Data)
	switch ev.Kind {
	case "model_call":
		s.said.Reset()
		s.saidAt = len(s.ag.Items())
		s.refresh()
		s.Emit(Event{"type": "model_call", "turn": d.Get("turn").Int()})
	case "stream":
		s.mu.Lock()
		retrying := s.retry != nil
		s.mu.Unlock()
		if retrying {
			s.Emit(Event{"type": "retry_end"})
		}
		data := d.Get("data")
		switch d.Get("event").String() {
		case "response.output_text.delta":
			delta := data.Get("delta").String()
			s.said.WriteString(delta)
			s.Emit(Event{"type": "text", "delta": delta})
		case "response.reasoning_summary_text.delta":
			s.Emit(Event{"type": "reasoning", "delta": data.Get("delta").String()})
		case "response.output_item.done", "response.completed", "response.reasoning_summary_part.done":
			s.Emit(Event{"type": "block_end"})
		}
	case "tool_start":
		s.turnTools++
		name := d.Get("name").String()
		s.Emit(Event{"type": "tool_start", "name": name, "args": value(d.Get("args"))})
		if out := d.Get("output"); name == "bash" && out.Type == gjson.String {
			s.tail = startTail(out.String(), func(text string) { s.Emit(Event{"type": "tool_output", "delta": text}) })
		}
	case "tool_end":
		if s.tail != nil {
			s.tail.stop()
			s.tail = nil
		}
		name := d.Get("name").String()
		output, ok, status := d.Get("result").String(), true, ""
		if name == "bash" {
			output, ok, status = bashParts(output)
		}
		s.refresh()
		s.Emit(Event{"type": "tool_end", "name": name, "output": clip(output, OutputMax), "ok": ok, "status": status})
	case "compaction_start":
		s.Emit(Event{"type": "compaction_start"})
	case "compaction", "compaction_failed":
		s.refresh()
		s.Emit(Event{"type": "compaction", "note": compactionNote(d), "state": s.State()})
	case "transcript_edit":
		s.refresh()
		ev := Event{"type": "context_edit", "you": d.Get("when").String() == "between turns", "note": editNote(d),
			"tokens_before": value(d.Get("tokens_before")), "tokens_after": value(d.Get("tokens_after_est")),
			"state": s.State()}
		if v := d.Get("viewed"); v.Exists() && v.Type != gjson.Null && v.Type != gjson.False {
			ev = Event{"type": "context_edit", "viewed": true, "note": viewedNote(v), "state": s.State()}
		}
		s.Emit(ev)
	case "delivered":
		text := d.Get("text").String()
		w := s.forgetText(text, "steer")
		var id any
		pictures := []string{}
		if w != nil {
			id = w.ID
		}
		for _, img := range d.Get("images").Array() {
			if data, ok := decodeDataURL(img.Get("image_url").String()); ok {
				if name, err := storeImage(s.Dir, data); err == nil {
					pictures = append(pictures, name)
				}
			}
		}
		s.Emit(Event{"type": "user", "text": text, "queued": true, "queue_id": id, "images": len(pictures),
			"pictures": pictures})
	case "retry":
		s.said.Reset() // the call streams the whole reply again
		ev := Event{"type": "retry"}
		for k, v := range objectOf(d) {
			ev[k] = v
		}
		s.Emit(ev)
	case "transport_fallback":
		s.said.Reset()
		ev := Event{"type": "transport_fallback"}
		for k, v := range objectOf(d) {
			ev[k] = v
		}
		s.Emit(ev)
	}
}

func objectOf(r gjson.Result) map[string]any {
	m, _ := value(r).(map[string]any)
	return m
}

// bashParts splits a bash result into its output, whether it succeeded, and its
// status ("2.0s", "exit 1 · 2.0s").
func bashParts(result string) (string, bool, string) {
	body, tail := result, ""
	if i := strings.LastIndexByte(result, '\n'); i >= 0 {
		body, tail = result[:i], result[i+1:]
	} else {
		body, tail = "", result
	}
	if !strings.HasPrefix(tail, "[") {
		body, tail = result, ""
	}
	ok := strings.HasPrefix(tail, "[exit 0")
	parts := []string{"not run"}
	if tail != "" {
		parts = strings.Split(strings.Trim(tail, "[]"), ", ")
	}
	if ok {
		parts = parts[1:]
	}
	return body, ok, strings.Join(parts, " · ")
}

// clip keeps the start and the end of a long text.
func clip(text string, limit int) string {
	r := []rune(text)
	if len(r) <= limit {
		return text
	}
	return string(r[:limit/2]) + fmt.Sprintf("\n… %s characters …\n", thousands(len(r)-limit)) + string(r[len(r)-limit/2:])
}

func thousands(n int) string {
	s := strconv.Itoa(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// tailer passes on what a running command prints to its output file.
type tailer struct {
	quit chan struct{}
	done chan struct{}
	once sync.Once
}

func startTail(path string, emit func(string)) *tailer {
	t := &tailer{quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(t.done)
		var pos int64
		var carry []byte
		skipped := false
		sent := 0
		tick := time.NewTicker(tailEvery)
		defer tick.Stop()
		for sent < OutputMax {
			select {
			case <-t.quit:
				return
			case <-tick.C:
			}
			raw := readFrom(path, pos, OutputMax*4)
			pos += int64(len(raw))
			raw = append(carry, raw...)
			cut := len(raw)
			for cut > 0 && cut > len(raw)-utf8.UTFMax && !utf8.Valid(raw[:cut]) {
				cut--
			}
			if !utf8.Valid(raw[:cut]) {
				cut = len(raw)
			}
			text := strings.ToValidUTF8(string(raw[:cut]), "�")
			carry = append([]byte(nil), raw[cut:]...)
			if !skipped { // the file's first line is the command itself
				i := strings.IndexByte(text, '\n')
				if i < 0 {
					carry = append([]byte(text), carry...)
					continue
				}
				text, skipped = text[i+1:], true
			}
			if text != "" {
				sent += len([]rune(text))
				emit(text)
			}
		}
	}()
	return t
}

func readFrom(path string, pos int64, n int) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(pos, io.SeekStart); err != nil {
		return nil
	}
	buf := make([]byte, n)
	k, _ := io.ReadFull(f, buf)
	return buf[:k]
}

// stop ends the tail and waits for it.
func (t *tailer) stop() {
	t.once.Do(func() { close(t.quit) })
	<-t.done
}

// ---- helpers --------------------------------------------------------------------------------------------------- //

func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// imageExt is the file extension of a picture kept with a session.
func imageExt(data []byte) string {
	switch http.DetectContentType(data) {
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	}
	return "png"
}

// storeImage keeps an image in dir/images under the next free number and
// returns its file name.
func storeImage(dir string, data []byte) (string, error) {
	folder := filepath.Join(dir, "images")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	entries, _ := os.ReadDir(folder)
	n := 0
	for _, e := range entries {
		if k, err := strconv.Atoi(strings.SplitN(e.Name(), ".", 2)[0]); err == nil && k > n {
			n = k
		}
	}
	name := fmt.Sprintf("%04d.%s", n+1, imageExt(data))
	return name, os.WriteFile(filepath.Join(folder, name), data, 0o644)
}

// imageParts are images as input_image parts of a message.
func imageParts(images []Image) []json.RawMessage {
	var out []json.RawMessage
	for _, img := range images {
		url := "data:" + http.DetectContentType(img.Data) + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
		raw, _ := json.Marshal(map[string]string{"type": "input_image", "image_url": url})
		out = append(out, raw)
	}
	return out
}

func decodeDataURL(url string) ([]byte, bool) {
	_, data, ok := strings.Cut(url, ",")
	if !ok {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(data)
	return b, err == nil
}

// saidItem is the part of a reply the person read before stopping it, as an
// assistant item of the format.
func saidItem(format, text string) json.RawMessage {
	t, _ := json.Marshal(text)
	switch format {
	case config.ProviderResponses:
		return json.RawMessage(`{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": ` + string(t) + `}]}`)
	case config.ProviderChat:
		return json.RawMessage(`{"role": "assistant", "content": ` + string(t) + `}`)
	case config.ProviderAnthropic:
		return json.RawMessage(`{"role": "assistant", "content": [{"type": "text", "text": ` + string(t) + `}]}`)
	}
	return nil
}

// appendJournal adds a record to the session's journal.
func appendJournal(dir string, turn int, kind string, kv ...any) {
	doc := config.NewDoc()
	_ = doc.SetRaw("ts", []byte(strconv.FormatFloat(float64(time.Now().UnixMilli())/1000, 'f', -1, 64)))
	_ = doc.Set("turn", turn)
	_ = doc.Set("kind", kind)
	for i := 0; i+1 < len(kv); i += 2 {
		_ = doc.Set(kv[i].(string), kv[i+1])
	}
	f, err := os.OpenFile(home.Session(dir).Journal(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(doc.Bytes(), '\n'))
}
