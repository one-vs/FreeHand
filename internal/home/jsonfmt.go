package home

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// FormatJSON re-lays out the JSON document raw the way files under the home
// directory are stored: one-space indentation, ", " never used between elements
// (a newline is), ": " after keys, empty containers as {} and [], and a final
// newline. Object key order, duplicate keys and number literals are kept exactly as
// they appear in raw; strings are decoded and escaped again so that equal strings
// always produce equal bytes. With ascii set every non-ASCII character is written
// as a \uXXXX escape (surrogate pairs above U+FFFF); otherwise it is written as
// UTF-8. A document that was already laid out this way comes back byte for byte.
func FormatJSON(raw []byte, ascii bool) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out bytes.Buffer
	out.Grow(len(raw) + len(raw)/4)
	w := writer{dec: dec, out: &out, ascii: ascii}
	if err := w.value(0); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("home: trailing data after JSON value")
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

type writer struct {
	dec   *json.Decoder
	out   *bytes.Buffer
	ascii bool
}

func (w *writer) indent(level int) {
	w.out.WriteByte('\n')
	for range level {
		w.out.WriteByte(' ')
	}
}

func (w *writer) value(level int) error {
	tok, err := w.dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		closing := byte('}')
		if t == '[' {
			closing = ']'
		}
		w.out.WriteByte(byte(t))
		first := true
		for w.dec.More() {
			if !first {
				w.out.WriteByte(',')
			}
			first = false
			w.indent(level + 1)
			if t == '{' {
				key, err := w.dec.Token()
				if err != nil {
					return err
				}
				s, ok := key.(string)
				if !ok {
					return fmt.Errorf("home: object key is %T", key)
				}
				w.str(s)
				w.out.WriteString(": ")
			}
			if err := w.value(level + 1); err != nil {
				return err
			}
		}
		if _, err := w.dec.Token(); err != nil {
			return err
		}
		if !first {
			w.indent(level)
		}
		w.out.WriteByte(closing)
	case string:
		w.str(t)
	case json.Number:
		w.out.WriteString(string(t))
	case bool:
		if t {
			w.out.WriteString("true")
		} else {
			w.out.WriteString("false")
		}
	case nil:
		w.out.WriteString("null")
	default:
		return fmt.Errorf("home: unexpected JSON token %T", tok)
	}
	return nil
}

const hexDigits = "0123456789abcdef"

func (w *writer) u4(r rune) {
	w.out.WriteString(`\u`)
	w.out.WriteByte(hexDigits[r>>12&0xf])
	w.out.WriteByte(hexDigits[r>>8&0xf])
	w.out.WriteByte(hexDigits[r>>4&0xf])
	w.out.WriteByte(hexDigits[r&0xf])
}

// str writes s as a JSON string literal.
func (w *writer) str(s string) {
	b := w.out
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
				w.u4(r)
			case !w.ascii || (r < 0x7f):
				b.WriteRune(r)
			case r > 0xffff:
				r -= 0x10000
				w.u4(0xd800 + (r>>10)&0x3ff)
				w.u4(0xdc00 + r&0x3ff)
			default:
				w.u4(r)
			}
		}
	}
	b.WriteByte('"')
}
