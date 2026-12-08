package control

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// kfmt shortens a token count: 48.2K, 1.5M, 999.
func kfmt(n float64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", n/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fK", n/1e3)
	}
	return strconv.FormatInt(int64(n), 10)
}

func plural(n int64) string {
	if n == 1 || n == -1 {
		return ""
	}
	return "s"
}

// rawText is a JSON value as text: strings as they are, numbers as written.
func rawText(v gjson.Result) string {
	if v.Type == gjson.String {
		return v.Str
	}
	if !v.Exists() {
		return "None"
	}
	return v.Raw
}

// compactionNote says what a compaction did, or why it was skipped.
func compactionNote(d gjson.Result) string {
	if e := d.Get("error"); truthyJSON(e) {
		return "Context compaction skipped: " + rawText(e)
	}
	return fmt.Sprintf("Context compacted: %s → ~%s tokens; original transcript archived",
		thousands(int(d.Get("tokens_before").Float())), thousands(int(d.Get("estimated_tokens_after").Float())))
}

// editNote says what a context edit did, in tokens: "48.2K → ≈9.6K tokens (-80%)";
// in items when no request has reported usage yet.
func editNote(d gjson.Result) string {
	t0 := float64(int64(d.Get("tokens_before").Float()))
	t1 := d.Get("tokens_after_est")
	var note string
	if t0 != 0 && t1.Exists() && t1.Type != gjson.Null {
		note = fmt.Sprintf("%s → ≈%s tokens (%+.0f%%)", kfmt(t0), kfmt(t1.Float()), 100*(t1.Float()-t0)/t0)
	} else {
		note = rawText(d.Get("before")) + " → " + rawText(d.Get("after")) + " items"
	}
	if images := d.Get("images_after").Int() - d.Get("images_before").Int(); images != 0 {
		note += fmt.Sprintf(" · %+d image%s", images, plural(images))
	}
	return note
}

// viewedNote lists the images a model put into its context: "2 images · 1400×954, 12 KB".
func viewedNote(viewed gjson.Result) string {
	var sizes []string
	for _, v := range viewed.Array() {
		if w := v.Get("w"); truthyJSON(w) && !(w.Type == gjson.Number && w.Num == 0) {
			sizes = append(sizes, rawText(v.Get("w"))+"×"+rawText(v.Get("h")))
		} else if kb := v.Get("kb"); kb.Exists() {
			sizes = append(sizes, rawText(kb)+" KB")
		} else {
			sizes = append(sizes, "0 KB")
		}
	}
	shown := sizes
	if len(shown) > 3 {
		shown = shown[:3]
	}
	text := strings.Join(shown, ", ")
	if len(sizes) > 3 {
		text += fmt.Sprintf(", +%d", len(sizes)-3)
	}
	return fmt.Sprintf("%d image%s · %s", len(sizes), plural(int64(len(sizes))), text)
}
