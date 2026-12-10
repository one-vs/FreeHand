package export

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

// CSS is the export's stylesheet.
const CSS = `
:root { --bg:#ffffff; --fg:#1f2328; --dim:#6e7781; --card:#f6f8fa; --line:#d8dee4; --accent:#0e8a7e; --ok:#1a7f37;
  --err:#cf222e; --add:#dafbe1; --del:#ffebe9; --code:#eff1f3; --you:#eef6f5; }
@media (prefers-color-scheme: dark) { :root { --bg:#0d1117; --fg:#e6edf3; --dim:#8b949e; --card:#161b22; --line:#30363d;
  --accent:#4fd1c5; --ok:#4eba65; --err:#ff6b6b; --add:#12301d; --del:#3d1a20; --code:#1f242c; --you:#122624; } }
* { box-sizing:border-box; }
body { margin:0; background:var(--bg); color:var(--fg); font:15px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",
  Helvetica,Arial,sans-serif; }
main { max-width:880px; margin:0 auto; padding:40px 20px 80px; }
header h1 { font-size:24px; line-height:1.3; margin:0 0 8px; }
.meta { color:var(--dim); font-size:13px; }
.stats { display:flex; flex-wrap:wrap; gap:8px; margin:16px 0 32px; }
.stat { background:var(--card); border:1px solid var(--line); border-radius:8px; padding:6px 12px; font-size:13px; }
.stat b { display:block; font-size:16px; }
.entry { margin:18px 0; }
.you { background:var(--you); border-left:3px solid var(--accent); border-radius:6px; padding:10px 14px;
  white-space:pre-wrap; overflow-wrap:anywhere; }
.label { font-size:12px; color:var(--dim); text-transform:uppercase; letter-spacing:.04em; margin-bottom:4px; }
.reply > :first-child { margin-top:0; } .reply > :last-child { margin-bottom:0; }
.reply pre, pre.out { background:var(--code); border-radius:6px; padding:10px 12px; overflow-x:auto; font-size:13px;
  line-height:1.45; }
code { font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace; font-size:.92em; }
.reply :not(pre) > code { background:var(--code); padding:1px 5px; border-radius:4px; }
.reply table { border-collapse:collapse; } .reply td, .reply th { border:1px solid var(--line); padding:4px 10px; }
details.tool { border:1px solid var(--line); border-radius:8px; background:var(--card); }
details.tool > summary { cursor:pointer; padding:8px 12px; list-style:none; display:flex; gap:8px; align-items:baseline;
  font-size:14px; }
details.tool > summary::-webkit-details-marker { display:none; }
details.tool[open] > summary { border-bottom:1px solid var(--line); }
.dot { color:var(--ok); } .bad .dot { color:var(--err); }
.name { font-weight:600; } .arg { font-family:ui-monospace,Menlo,monospace; font-size:13px; overflow:hidden;
  text-overflow:ellipsis; white-space:nowrap; flex:1; min-width:0; } .side { color:var(--dim); font-size:12px; white-space:nowrap; }
details.tool .body { padding:4px 12px 12px; }
pre.out { margin:8px 0 0; white-space:pre-wrap; overflow-wrap:anywhere; }
.diff { font-family:ui-monospace,Menlo,monospace; font-size:13px; line-height:1.45; overflow-x:auto; margin-top:8px; }
.diff div { white-space:pre; padding:0 8px; } .diff .a { background:var(--add); } .diff .d { background:var(--del); }
.diff .f { color:var(--dim); padding-top:6px; }
.note { color:var(--dim); font-size:13px; text-align:center; margin:22px 0; }
.note::before, .note::after { content:"—"; margin:0 8px; color:var(--line); }
.done { border-left:3px solid var(--ok); padding:2px 14px; }
img.att { max-width:100%; border-radius:6px; border:1px solid var(--line); margin-top:8px; display:block; }
footer { color:var(--dim); font-size:12px; margin-top:48px; text-align:center; }
`

var md = goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough))

// Markdown renders CommonMark with tables and strikethrough; raw HTML is not passed through.
func Markdown(text string) string {
	var b bytes.Buffer
	if md.Convert([]byte(text), &b) != nil {
		return "<p>" + esc(text) + "</p>\n"
	}
	return b.String()
}

func esc(s string) string { return html.EscapeString(s) }

func img(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	mime := ImageMime(data)
	if mime == "" || len(data) > 8_000_000 {
		return ""
	}
	return fmt.Sprintf(`<img class="att" alt="%s" src="data:%s;base64,%s">`, esc(filepath.Base(path)), mime,
		base64.StdEncoding.EncodeToString(data))
}

func tool(cls, name, arg, side, body string, open bool) string {
	o := ""
	if open {
		o = " open"
	}
	return fmt.Sprintf(`<details class="tool %s"%s><summary><span class="dot">●</span><span class="name">%s</span>`+
		`<span class="arg">%s</span><span class="side">%s</span></summary><div class="body">%s</div></details>`,
		cls, o, esc(name), esc(arg), esc(side), body)
}

func diff(patch string) string {
	var rows strings.Builder
	for _, line := range splitLines(patch) {
		if line == "*** Begin Patch" || line == "*** End Patch" {
			continue
		}
		cls := ""
		switch {
		case strings.HasPrefix(line, "***"), strings.HasPrefix(line, "@@"):
			cls = "f"
		case strings.HasPrefix(line, "+"):
			cls = "a"
		case strings.HasPrefix(line, "-"):
			cls = "d"
		}
		text := esc(line)
		if text == "" {
			text = " "
		}
		fmt.Fprintf(&rows, `<div class="%s">%s</div>`, cls, text)
	}
	return `<div class="diff">` + rows.String() + `</div>`
}

// splitLines splits on line ends the way str.splitlines does for \n, \r\n and \r.
func splitLines(s string) []string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// KFmt is a token count in K or M.
func KFmt(n float64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", n/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fK", n/1e3)
	}
	return fmt.Sprint(int64(n))
}

// EditNote is what a context edit did, in tokens, or in items when no request has reported usage yet.
func EditNote(ev gjson.Result) string {
	t0, t1 := ev.Get("tokens_before").Int(), ev.Get("tokens_after_est")
	var note string
	if t0 != 0 && t1.Exists() && t1.Type != gjson.Null {
		note = fmt.Sprintf("%s → ≈%s tokens (%+.0f%%)", KFmt(float64(t0)), KFmt(t1.Float()),
			100*(t1.Float()-float64(t0))/float64(t0))
	} else {
		note = fmt.Sprintf("%s → %s items", pyValue(ev.Get("items_before")), pyValue(ev.Get("items_after")))
	}
	if images := ev.Get("images_after").Int() - ev.Get("images_before").Int(); images != 0 {
		s := "s"
		if images == 1 || images == -1 {
			s = ""
		}
		note += fmt.Sprintf(" · %+d image%s", images, s)
	}
	return note
}

// ViewedNote describes the images a model put into its context to view them.
func ViewedNote(viewed gjson.Result) string {
	var sizes []string
	for _, v := range viewed.Array() {
		if w := v.Get("w"); w.Exists() && w.Type != gjson.Null && !(w.Type == gjson.Number && w.Num == 0) {
			sizes = append(sizes, fmt.Sprintf("%s×%s", pyValue(w), pyValue(v.Get("h"))))
		} else {
			kb := "0"
			if k := v.Get("kb"); k.Exists() {
				kb = pyValue(k)
			}
			sizes = append(sizes, kb+" KB")
		}
	}
	shown := strings.Join(sizes[:min(3, len(sizes))], ", ")
	if len(sizes) > 3 {
		shown += fmt.Sprintf(", +%d", len(sizes)-3)
	}
	s := "s"
	if len(sizes) == 1 {
		s = ""
	}
	return fmt.Sprintf("%d image%s · %s", len(sizes), s, shown)
}

// CompactionNote describes a compaction or why it was skipped.
func CompactionNote(ev gjson.Result) string {
	if e := ev.Get("error"); e.Exists() && e.String() != "" {
		return "Context compaction skipped: " + pyValue(e)
	}
	return fmt.Sprintf("Context compacted: %s → ~%s tokens; original transcript archived",
		thousands(ev.Get("tokens_before").Int()), thousands(ev.Get("estimated_tokens_after").Int()))
}

// pyValue is a JSON value the way str() shows it.
func pyValue(r gjson.Result) string {
	switch r.Type {
	case gjson.String:
		return r.Str
	case gjson.Null:
		return "None"
	case gjson.True:
		return "True"
	case gjson.False:
		return "False"
	}
	if !r.Exists() {
		return "None"
	}
	return r.Raw
}

func thousands(n int64) string {
	s := fmt.Sprint(n)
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

// now is the export time; replaced in tests.
var now = time.Now

// HTML is the whole session as one self-contained page.
func HTML(d string) string {
	info, _ := session.ReadInfo(d)
	meta := info.Meta
	cfg := gjson.Parse("{}")
	if raw, err := home.ReadFile(filepath.Join(d, "config.json")); err == nil && gjson.ValidBytes(raw) {
		cfg = gjson.ParseBytes(raw)
	}
	title := info.Title
	if title == "" {
		title = filepath.Base(d)
	}
	images := StoredImages(d)
	cwd := info.Cwd
	if cwd == "" {
		cwd = "/"
	}
	rel := func(p string) string {
		if filepath.IsAbs(p) {
			if r, err := filepath.Rel(cwd, p); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				return r
			}
		}
		return p
	}
	var out []string
	for _, e := range Timeline(d) {
		switch e.Kind {
		case "user":
			var pics strings.Builder
			for range e.Images {
				if len(images) > 0 {
					pics.WriteString(img(images[0]))
					images = images[1:]
				}
			}
			label := "You"
			if e.Queued {
				label += " · sent while the model worked"
			}
			out = append(out, fmt.Sprintf(`<div class="entry"><div class="label">%s</div><div class="you">%s</div>%s</div>`,
				label, esc(e.Text), pics.String()))
		case "shared":
			out = append(out, `<div class="entry"><div class="label">You · shared output</div><pre class="out">`+esc(e.Text)+`</pre></div>`)
		case "assistant":
			out = append(out, `<div class="entry reply">`+Markdown(e.Text)+`</div>`)
		case "bash":
			command := e.Args.Get("command").String()
			if command == "" {
				command = e.Args.Get("_truncated").String()
			}
			ok, side := false, "interrupted"
			if r := e.Result; r != nil {
				ok = r.Get("exit_code").Type == gjson.Number && r.Get("exit_code").Num == 0 && !r.Get("killed").Bool()
				if r.Get("killed").Bool() {
					side = "killed (timeout)"
				} else {
					side = "exit " + pyValue(r.Get("exit_code"))
				}
				if dur := r.Get("duration_s"); dur.Exists() && dur.Type != gjson.Null {
					side += " · " + pyValue(dur) + "s"
				}
			}
			lines := splitLines(strings.TrimRight(BashOutput(e), "\n"))
			if len(lines) > MaxOutputLines {
				half := MaxOutputLines / 2
				lines = append(append(append([]string{}, lines[:half]...), fmt.Sprintf("… %d lines …", len(lines)-MaxOutputLines)), lines[len(lines)-half:]...)
			}
			body := `<pre class="out"><code>$ ` + esc(command) + `</code></pre>`
			if len(lines) > 0 {
				body += `<pre class="out">` + esc(strings.Join(lines, "\n")) + `</pre>`
			}
			first := ""
			if command != "" {
				first = splitLines(command + "\n")[0]
			}
			out = append(out, `<div class="entry">`+tool(cls(ok), "Bash", first, side, body, false)+`</div>`)
		case "apply_patch":
			patch := e.Args.Get("patch").String()
			if patch == "" {
				patch = e.Args.Get("_truncated").String()
			}
			var files []string
			if e.Result != nil && e.Result.Get("files").IsArray() && len(e.Result.Get("files").Array()) > 0 {
				for _, f := range e.Result.Get("files").Array() {
					files = append(files, rel(f.String()))
				}
			} else {
				for _, ln := range splitLines(patch) {
					for _, p := range []string{"*** Update File:", "*** Add File:", "*** Delete File:"} {
						if strings.HasPrefix(ln, p) {
							_, f, _ := strings.Cut(ln, ":")
							files = append(files, rel(strings.TrimSpace(f)))
						}
					}
				}
			}
			adds, dels := 0, 0
			for _, ln := range splitLines(patch) {
				if strings.HasPrefix(ln, "+") {
					adds++
				} else if strings.HasPrefix(ln, "-") {
					dels++
				}
			}
			ok := e.Result == nil || e.Result.Get("ok").Type != gjson.False
			body := diff(patch)
			if !ok {
				body += `<pre class="out">` + esc(e.Result.Get("error").String()) + `</pre>`
			}
			out = append(out, `<div class="entry">`+tool(cls(ok), "Edit", strings.Join(files, ", "),
				fmt.Sprintf("+%d −%d", adds, dels), body, false)+`</div>`)
		case "view_image":
			path := ""
			if e.Result != nil {
				path = e.Result.Get("path").String()
			}
			if path == "" {
				path = e.Args.Get("path").String()
			}
			ok := e.Result == nil || e.Result.Get("ok").Type != gjson.False
			body := ""
			if ok {
				body = img(path)
			}
			out = append(out, `<div class="entry">`+tool(cls(ok), "View", rel(path), "", body, false)+`</div>`)
		case "finish":
			cut := ""
			if e.Partial {
				cut = `<p class="note">… the rest of this reply was not kept in the log</p>`
			}
			out = append(out, `<div class="entry done reply">`+Markdown(e.Summary)+cut+`</div>`)
		case "edit":
			if v := e.Event.Get("viewed"); truthy(v) {
				out = append(out, `<div class="entry">`+tool("", "View", ViewedNote(v), "", "", false)+`</div>`)
				continue
			}
			who := "The model edited its context"
			if e.You {
				who = "You edited the context"
			}
			out = append(out, `<div class="note">✂ `+who+`: `+esc(EditNote(e.Event))+`</div>`)
		case "compaction", "compaction_failed":
			out = append(out, `<div class="note">`+esc(CompactionNote(e.Event))+`</div>`)
		case "interrupt":
			out = append(out, `<div class="note">Interrupted</div>`)
		case "refusal":
			out = append(out, `<div class="note">The model declined to continue</div>`)
		}
	}
	var stats [][2]string
	if meta.Exists() && len(meta.Map()) > 0 {
		inp := meta.Get("input_tokens").Int()
		cached := "–"
		if inp != 0 {
			cached = fmt.Sprintf("%.0f%%", 100*float64(meta.Get("cached_tokens").Int())/float64(inp))
		}
		chatgpt := meta.Get("auth").String() == "chatgpt"
		cost := "unknown"
		if k := meta.Get("cost_known"); !k.Exists() || truthy(k) {
			cost = fmt.Sprintf("$%.2f", meta.Get("cost_usd").Float())
			if chatgpt {
				cost = "≈" + cost
			}
		}
		costLabel := "Cost"
		if chatgpt {
			costLabel = "Cost at API prices"
		}
		count := func(k string) string {
			if v := meta.Get(k); v.Exists() {
				return pyValue(v)
			}
			return "0"
		}
		stats = [][2]string{{"Model calls", count("model_calls")}, {"Tool calls", count("tool_calls")},
			{"Input tokens", thousands(inp)}, {"Cached", cached}, {"Output tokens", thousands(meta.Get("output_tokens").Int())},
			{costLabel, cost}, {"Context edits", count("transcript_edits")}}
	}
	started := strings.ReplaceAll(info.Created, "T", " ")
	if r := []rune(started); len(r) > 16 {
		started = string(r[:16])
	}
	var head strings.Builder
	fmt.Fprintf(&head, `<header><h1>%s</h1><div class="meta">%s · %s · %s · started %s</div></header>`,
		esc(title), esc(cfgText(cfg, "model")), esc(cfgText(cfg, "reasoning_effort")), esc(info.Cwd), esc(started))
	head.WriteString(`<div class="stats">`)
	for _, s := range stats {
		fmt.Fprintf(&head, `<div class="stat"><b>%s</b>%s</div>`, esc(s[1]), esc(s[0]))
	}
	head.WriteString(`</div>`)
	return `<!doctype html><html lang="en"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<title>` + esc(title) + ` · Freehand</title><style>` + CSS + `</style></head><body><main>` + head.String() +
		strings.Join(out, "\n") +
		fmt.Sprintf(`<footer>Exported from Freehand %s on %s · session %s</footer></main></body></html>`+"\n",
			agent.Version, now().Format("2006-01-02 15:04"), esc(filepath.Base(d)))
}

func cfgText(cfg gjson.Result, key string) string {
	if v := cfg.Get(key); truthy(v) {
		return pyValue(v)
	}
	return ""
}

func cls(ok bool) string {
	if ok {
		return ""
	}
	return "bad"
}

func truthy(r gjson.Result) bool {
	switch r.Type {
	case gjson.String:
		return r.Str != ""
	case gjson.Number:
		return r.Num != 0
	case gjson.True:
		return true
	case gjson.JSON:
		return len(r.Array()) > 0 || len(r.Map()) > 0
	}
	return false
}
