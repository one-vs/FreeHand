package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The session files (journal.jsonl, meta.json) and the hashes and size estimates the
// loop computes are defined by a JSON text: separators ", " and ": ", key order as
// inserted, floats in shortest round-trip form with ".0" kept, strings escaped only
// where JSON requires it. node is a parsed JSON value that can be written back in
// that form.

type node struct {
	kind  byte // 'o' object, 'a' array, 's' string, 'n' number, 't' true, 'f' false, 'z' null
	s     string
	keys  []string
	vals  []*node
	elems []*node
}

func parseNode(raw []byte) (*node, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	n, err := decodeNode(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return n, nil
}

func mustNode(raw []byte) *node {
	n, err := parseNode(raw)
	if err != nil {
		return &node{kind: 'z'}
	}
	return n
}

func decodeNode(dec *json.Decoder) (*node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			n := &node{kind: 'o'}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeNode(dec)
				if err != nil {
					return nil, err
				}
				n.keys = append(n.keys, kt.(string))
				n.vals = append(n.vals, v)
			}
			_, err := dec.Token()
			return n, err
		}
		n := &node{kind: 'a', elems: []*node{}}
		for dec.More() {
			v, err := decodeNode(dec)
			if err != nil {
				return nil, err
			}
			n.elems = append(n.elems, v)
		}
		_, err := dec.Token()
		return n, err
	case string:
		return &node{kind: 's', s: t}, nil
	case json.Number:
		return &node{kind: 'n', s: string(t)}, nil
	case bool:
		if t {
			return &node{kind: 't'}, nil
		}
		return &node{kind: 'f'}, nil
	case nil:
		return &node{kind: 'z'}, nil
	}
	return nil, fmt.Errorf("unexpected token %v", tok)
}

func strNode(s string) *node { return &node{kind: 's', s: s} }

// get returns the value of key in an object, or nil.
func (n *node) get(key string) *node {
	if n == nil || n.kind != 'o' {
		return nil
	}
	for i := len(n.keys) - 1; i >= 0; i-- {
		if n.keys[i] == key {
			return n.vals[i]
		}
	}
	return nil
}

func (n *node) has(key string) bool { return n.get(key) != nil }

// str returns the string value, or "" for anything else.
func (n *node) str() string {
	if n == nil || n.kind != 's' {
		return ""
	}
	return n.s
}

func (n *node) isStr() bool { return n != nil && n.kind == 's' }

// typ is the "type" field of an object when it is a string.
func (n *node) typ() string { return n.get("type").str() }

// truthy is JSON truthiness: false, null, 0, "", [] and {} are false.
func (n *node) truthy() bool {
	if n == nil {
		return false
	}
	switch n.kind {
	case 't':
		return true
	case 's':
		return n.s != ""
	case 'n':
		f, err := strconv.ParseFloat(n.s, 64)
		return err != nil || f != 0
	case 'o':
		return len(n.keys) > 0
	case 'a':
		return len(n.elems) > 0
	}
	return false
}

// set replaces key's value in place or appends it.
func (n *node) set(key string, v *node) {
	for i, k := range n.keys {
		if k == key {
			n.vals[i] = v
			return
		}
	}
	n.keys = append(n.keys, key)
	n.vals = append(n.vals, v)
}

func (n *node) del(key string) bool {
	for i, k := range n.keys {
		if k == key {
			n.keys = append(n.keys[:i:i], n.keys[i+1:]...)
			n.vals = append(n.vals[:i:i], n.vals[i+1:]...)
			return true
		}
	}
	return false
}

type pyOpts struct {
	compact  bool // separators "," and ":" instead of ", " and ": "
	ascii    bool // non-ASCII characters as \uXXXX
	sortKeys bool
}

func (n *node) dump(o pyOpts) string {
	var b strings.Builder
	n.write(&b, o)
	return b.String()
}

func (n *node) raw() json.RawMessage { return json.RawMessage(n.dump(pyOpts{})) }

func (n *node) write(b *strings.Builder, o pyOpts) {
	item, key := ", ", ": "
	if o.compact {
		item, key = ",", ":"
	}
	switch n.kind {
	case 'o':
		idx := make([]int, len(n.keys))
		for i := range idx {
			idx[i] = i
		}
		if o.sortKeys {
			sort.SliceStable(idx, func(a, c int) bool { return n.keys[idx[a]] < n.keys[idx[c]] })
		}
		b.WriteByte('{')
		for j, i := range idx {
			if j > 0 {
				b.WriteString(item)
			}
			writePyString(b, n.keys[i], o.ascii)
			b.WriteString(key)
			n.vals[i].write(b, o)
		}
		b.WriteByte('}')
	case 'a':
		b.WriteByte('[')
		for i, e := range n.elems {
			if i > 0 {
				b.WriteString(item)
			}
			e.write(b, o)
		}
		b.WriteByte(']')
	case 's':
		writePyString(b, n.s, o.ascii)
	case 'n':
		b.WriteString(pyNumber(n.s))
	case 't':
		b.WriteString("true")
	case 'f':
		b.WriteString("false")
	default:
		b.WriteString("null")
	}
}

// pyNumber writes a number literal as a decoded-and-re-encoded value: integers
// unchanged, floats in shortest round-trip form.
func pyNumber(lit string) string {
	if !strings.ContainsAny(lit, ".eE") {
		return lit
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		return lit
	}
	return pyFloat(f)
}

const hexDigits = "0123456789abcdef"

func writePyString(b *strings.Builder, s string, ascii bool) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20:
				u4(b, r)
			case ascii && r > 0x7e && r != 0x7f:
				if r > 0xffff {
					r -= 0x10000
					u4(b, 0xd800+(r>>10))
					u4(b, 0xdc00+(r&0x3ff))
				} else {
					u4(b, r)
				}
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

func u4(b *strings.Builder, r rune) {
	b.WriteString(`\u`)
	for shift := 12; shift >= 0; shift -= 4 {
		b.WriteByte(hexDigits[(r>>shift)&0xf])
	}
}

func pyStr(s string) string {
	var b strings.Builder
	writePyString(&b, s, false)
	return b.String()
}

// pyFloat is the shortest decimal that reads back as f, laid out with a fixed
// point for exponents -4..15 (keeping ".0" for whole numbers) and as d.ddde±XX
// otherwise.
func pyFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	sign := ""
	if s[0] == '-' {
		sign, s = "-", s[1:]
	}
	ei := strings.IndexByte(s, 'e')
	mant, exp := s[:ei], s[ei+1:]
	e, _ := strconv.Atoi(exp)
	digits := strings.Replace(mant, ".", "", 1)
	if e >= -4 && e < 16 {
		var out string
		if e >= 0 {
			if len(digits) <= e+1 {
				out = digits + strings.Repeat("0", e+1-len(digits)) + ".0"
			} else {
				out = digits[:e+1] + "." + digits[e+1:]
			}
		} else {
			out = "0." + strings.Repeat("0", -e-1) + digits
		}
		return sign + out
	}
	m := digits[:1]
	if len(digits) > 1 {
		m += "." + digits[1:]
	}
	es := "+"
	if e < 0 {
		es, e = "-", -e
	}
	return fmt.Sprintf("%s%se%s%02d", sign, m, es, e)
}

// pyRound rounds to n decimal places the way a correctly rounded decimal
// conversion does.
func pyRound(f float64, n int) float64 {
	v, err := strconv.ParseFloat(strconv.FormatFloat(f, 'f', n, 64), 64)
	if err != nil {
		return f
	}
	return v
}

// commas formats an integer with thousands separators.
func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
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

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// clipRunes keeps the first n characters of s.
func clipRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// obj is an ordered JSON object of Go values, written in the session-file form.
// Values: nil, bool, int, int64, float64, string, json.RawMessage (re-encoded),
// *node, *obj, []any, []string.
type obj struct {
	keys []string
	vals map[string]any
}

func newObj(kv ...any) *obj {
	o := &obj{vals: map[string]any{}}
	for i := 0; i+1 < len(kv); i += 2 {
		o.set(kv[i].(string), kv[i+1])
	}
	return o
}

func (o *obj) set(k string, v any) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *obj) del(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, key := range o.keys {
		if key == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
}

func (o *obj) dump() string {
	var b strings.Builder
	writeValue(&b, o)
	return b.String()
}

func writeValue(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString(pyFloat(x))
	case string:
		writePyString(b, x, false)
	case json.RawMessage:
		n, err := parseNode(x)
		if err != nil {
			b.WriteString("null")
			return
		}
		n.write(b, pyOpts{})
	case *node:
		x.write(b, pyOpts{})
	case *obj:
		b.WriteByte('{')
		for i, k := range x.keys {
			if i > 0 {
				b.WriteString(", ")
			}
			writePyString(b, k, false)
			b.WriteString(": ")
			writeValue(b, x.vals[k])
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			writeValue(b, e)
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			writePyString(b, e, false)
		}
		b.WriteByte(']')
	default:
		js, _ := json.Marshal(x)
		b.Write(js)
	}
}

// fromNode converts a parsed value to the Go values obj holds: numbers become
// int64 or float64 by their literal, objects *obj, arrays []any.
func fromNode(n *node) any {
	switch n.kind {
	case 's':
		return n.s
	case 'n':
		if !strings.ContainsAny(n.s, ".eE") {
			if i, err := strconv.ParseInt(n.s, 10, 64); err == nil {
				return i
			}
		}
		f, _ := strconv.ParseFloat(n.s, 64)
		return f
	case 't':
		return true
	case 'f':
		return false
	case 'o':
		o := newObj()
		for i, k := range n.keys {
			o.set(k, fromNode(n.vals[i]))
		}
		return o
	case 'a':
		out := make([]any, len(n.elems))
		for i, e := range n.elems {
			out[i] = fromNode(e)
		}
		return out
	}
	return nil
}
