package workbench

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// str is data[key] when it is a string, else "".
func str(data map[string]any, key string) string {
	s, _ := data[key].(string)
	return s
}

// truthy follows the page's notion of a set value: not null, false, 0 or "".
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// intValue is v as an integer: a JSON integer, or with loose set, a numeric string.
func intValue(v any, strict bool) (int, bool) {
	switch x := v.(type) {
	case nil:
		return 0, strict
	case float64:
		if x != math.Trunc(x) || math.Abs(x) > 1<<53 {
			return 0, false
		}
		return int(x), true
	case string:
		if strict {
			return 0, false
		}
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	}
	return 0, false
}

// intOf is v as an integer, def when v is empty, and a 400 when it is not a number.
func intOf(v any, def int) int {
	if !truthy(v) {
		return def
	}
	n, ok := intValue(v, false)
	require(ok, "Expected a number.")
	return n
}

// resolve is the absolute, symlink-free form of p. The part of p that does not
// exist yet is kept as written.
func resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(resolve(parent), filepath.Base(abs))
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// within reports whether path is root or below it.
func within(root, path string) bool {
	if samePath(root, path) {
		return true
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// inside resolves raw against root and refuses a path outside root (403) or,
// when exists is set, a missing one (404).
func inside(root, raw string, exists bool) string {
	for _, c := range raw {
		require(c >= 32, "Invalid path.")
	}
	root = resolve(root)
	p := raw
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, raw)
	}
	p = resolve(p)
	require(within(root, p), "That path is outside this working folder.", 403)
	if exists {
		_, err := os.Stat(p)
		require(err == nil, "That path no longer exists.", 404)
	}
	return p
}

// pyJSON lays out a JSON value the way the stored drafts are written:
// ", " between elements and ": " after keys, keys in their order, non-ASCII as is.
func pyJSON(raw []byte) string {
	var b bytes.Buffer
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	writeTokens(&b, dec)
	return b.String()
}

// asciiJSON is a map of strings as JSON with every non-ASCII character and "<"
// escaped, safe inside a <script>.
func asciiJSON(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(quoteASCII(k))
		b.WriteString(": ")
		b.WriteString(quoteASCII(values[k]))
	}
	b.WriteByte('}')
	return b.String()
}

func quoteASCII(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '<' || r < 0x20 || r >= 0x80:
			if r > 0xffff {
				r -= 0x10000
				b.WriteString(`\u` + hex4(0xd800+(r>>10)) + `\u` + hex4(0xdc00+(r&0x3ff)))
			} else {
				b.WriteString(`\u` + hex4(r))
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func hex4(r rune) string {
	s := strconv.FormatInt(int64(r), 16)
	return strings.Repeat("0", 4-len(s)) + s
}

func writeTokens(b *bytes.Buffer, dec *json.Decoder) {
	tok, err := dec.Token()
	if err != nil {
		return
	}
	writeValue(b, dec, tok)
}

func writeValue(b *bytes.Buffer, dec *json.Decoder, tok json.Token) {
	switch t := tok.(type) {
	case json.Delim:
		closing := json.Delim('}')
		if t == '[' {
			closing = ']'
		}
		b.WriteRune(rune(t))
		first := true
		for {
			next, err := dec.Token()
			if err != nil {
				return
			}
			if next == closing {
				break
			}
			if !first {
				b.WriteString(", ")
			}
			first = false
			if t == '{' {
				b.WriteString(quoteUTF8(next.(string)))
				b.WriteString(": ")
				next, err = dec.Token()
				if err != nil {
					return
				}
			}
			writeValue(b, dec, next)
		}
		b.WriteRune(rune(closing))
	case string:
		b.WriteString(quoteUTF8(t))
	case json.Number:
		b.WriteString(t.String())
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case nil:
		b.WriteString("null")
	}
}

func quoteUTF8(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimRight(b.String(), "\n")
}
