package agent

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"strconv"
	"strings"
)

// imageTokensEst is a rough per-image token figure for the context estimate after
// an edit (images are large in bytes but small in tokens).
const imageTokensEst = 1500

// viewLabelChars is the text a model may add beside the images it views.
const viewLabelChars = 400

func isImageType(t string) bool { return t == "input_image" || t == "image" || t == "image_url" }

// textSize is the JSON length of items without image data, and the number of
// images.
func textSize(items *node) (int, int) {
	images := 0
	var strip func(v *node) *node
	strip = func(v *node) *node {
		switch v.kind {
		case 'o':
			if isImageType(v.typ()) {
				images++
				return &node{kind: 'o', keys: []string{"type"}, vals: []*node{v.get("type")}}
			}
			out := &node{kind: 'o'}
			for i, k := range v.keys {
				out.keys = append(out.keys, k)
				out.vals = append(out.vals, strip(v.vals[i]))
			}
			return out
		case 'a':
			out := &node{kind: 'a', elems: make([]*node, len(v.elems))}
			for i, e := range v.elems {
				out.elems[i] = strip(e)
			}
			return out
		}
		return v
	}
	return runeLen(strip(items).dump(pyOpts{})), images
}

// estimateAfterEdit estimates the context after an edit from the context before
// it (t0 tokens): text scaled by its size, images counted. ok is false when there
// is nothing to scale from.
func estimateAfterEdit(t0 int64, before, after *node) (est int64, ok bool, imgBefore, imgAfter int) {
	b, bi := textSize(before)
	a, ai := textSize(after)
	if t0 == 0 || b == 0 {
		return 0, false, bi, ai
	}
	text := max(t0-int64(bi)*imageTokensEst, 0)
	v := float64(text)*float64(a)/float64(b) + float64(ai*imageTokensEst)
	return int64(math.RoundToEven(v)), true, bi, ai
}

// imagePayload is an image part's data (a data: URL, base64, or a URL).
func imagePayload(part *node) string {
	if part.typ() == "image" {
		src := part.get("source")
		if d := src.get("data"); d.truthy() {
			return valueString(d)
		}
		return valueString(src.get("url"))
	}
	u := part.get("image_url")
	if u != nil && u.kind == 'o' {
		u = u.get("url")
	}
	return valueString(u)
}

// valueString is a value as text: a string itself, null/absent/false-y as "".
func valueString(n *node) string {
	if !n.truthy() {
		return ""
	}
	if n.isStr() {
		return n.s
	}
	return n.dump(pyOpts{})
}

type editToken struct {
	kind byte // 't' text, 'i' image data, 'u' a user message's own fields, 'o' anything else
	data string
}

// editTokens flattens a transcript for comparing two versions of it. A string
// content and a list of one text block are the same text.
func editTokens(v *node, out *[]editToken) {
	if v == nil {
		return
	}
	switch v.kind {
	case 's':
		*out = append(*out, editToken{'t', v.s})
	case 'a':
		for _, e := range v.elems {
			editTokens(e, out)
		}
	case 'o':
		t := v.get("type")
		ts := t.str()
		textType := t == nil || t.kind == 'z' || ts == "text" || ts == "input_text" || ts == "output_text"
		switch {
		case isImageType(ts):
			*out = append(*out, editToken{'i', imagePayload(v)})
		case textType && v.get("text").isStr() && !v.has("content"):
			*out = append(*out, editToken{'t', v.get("text").s})
		default:
			own := &node{kind: 'o'}
			for i, k := range v.keys {
				if k != "content" {
					own.keys = append(own.keys, k)
					own.vals = append(own.vals, v.vals[i])
				}
			}
			kind := byte('o')
			ot := own.get("type")
			if own.get("role").str() == "user" && (ot == nil || ot.kind == 'z' || ot.str() == "message") {
				kind = 'u'
			}
			*out = append(*out, editToken{kind, own.dump(pyOpts{sortKeys: true})})
			editTokens(v.get("content"), out)
		}
	case 'z':
	default:
		*out = append(*out, editToken{'o', v.dump(pyOpts{ascii: true})})
	}
}

// viewedImages: when an edit only puts images into the transcript (the way the
// prompt tells the model to view one), the new images' sizes; nil when it changed
// anything else.
func viewedImages(before, after *node) []any {
	var a, b []editToken
	editTokens(before, &a)
	editTokens(after, &b)
	had := map[string]bool{}
	for _, t := range a {
		if t.kind == 'i' {
			had[t.data] = true
		}
	}
	var added []string
	for _, t := range b {
		if t.kind == 'i' && !had[t.data] {
			added = append(added, t.data)
		}
	}
	if len(added) == 0 {
		return nil
	}
	drop := func(ts []editToken) []editToken {
		var out []editToken
		for _, t := range ts {
			if t.kind != 'i' {
				out = append(out, t)
			}
		}
		return out
	}
	a, b = drop(a), drop(b)
	i, label := 0, 0
	for _, t := range b {
		switch {
		case i < len(a) && t == a[i]:
			i++
		case t.kind == 't':
			label += runeLen(t.data)
		case t.kind != 'u':
			return nil
		}
	}
	if i < len(a) || label > viewLabelChars {
		return nil
	}
	out := make([]any, len(added))
	for k, d := range added {
		out[k] = imageSize(d)
	}
	return out
}

const b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// imageSize is {"kb", "w", "h"} of a base64 image (width and height when its
// header gives them).
func imageSize(payload string) *obj {
	b64 := payload
	if strings.HasPrefix(payload, "data:") {
		if _, after, ok := strings.Cut(payload, "base64,"); ok {
			b64 = after
		}
	}
	out := newObj("kb", int64(len(b64)*3/4/1024))
	headSrc := b64
	if len(headSrc) > 87_384 {
		headSrc = headSrc[:87_384]
	}
	var clean strings.Builder
	for i := 0; i < len(headSrc); i++ {
		if strings.IndexByte(b64Alphabet, headSrc[i]) >= 0 {
			clean.WriteByte(headSrc[i])
		}
	}
	s := clean.String()
	if r := len(s) % 4; r != 0 {
		s += strings.Repeat("=", 4-r)
	}
	head, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return out
	}
	switch {
	case len(head) >= 24 && string(head[:8]) == "\x89PNG\r\n\x1a\n":
		out.set("w", int64(binary.BigEndian.Uint32(head[16:20])))
		out.set("h", int64(binary.BigEndian.Uint32(head[20:24])))
	case len(head) >= 10 && (string(head[:6]) == "GIF87a" || string(head[:6]) == "GIF89a"):
		out.set("w", int64(binary.LittleEndian.Uint16(head[6:8])))
		out.set("h", int64(binary.LittleEndian.Uint16(head[8:10])))
	case len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff:
		i := 2
		for i+9 < len(head) && head[i] == 0xff {
			marker, length := head[i+1], int(binary.BigEndian.Uint16(head[i+2:i+4]))
			if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
				out.set("h", int64(binary.BigEndian.Uint16(head[i+5:i+7])))
				out.set("w", int64(binary.BigEndian.Uint16(head[i+7:i+9])))
				break
			}
			i += 2 + length
		}
	}
	return out
}

func itoa(n int) string { return strconv.Itoa(n) }
