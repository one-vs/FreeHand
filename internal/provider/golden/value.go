package golden

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// value is a decoded JSON value that keeps object key order and number literals.
type value struct {
	kind byte // 'o' object, 'a' array, 's' string, 'n' number, 'b' bool, 'z' null
	keys []string
	vals []*value
	str  string // string text, number literal, "true"/"false"
}

func parse(raw []byte) (*value, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decode(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}

func decode(dec *json.Decoder) (*value, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			v := &value{kind: 'o'}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				child, err := decode(dec)
				if err != nil {
					return nil, err
				}
				v.keys = append(v.keys, kt.(string))
				v.vals = append(v.vals, child)
			}
			_, err := dec.Token()
			return v, err
		}
		v := &value{kind: 'a'}
		for dec.More() {
			child, err := decode(dec)
			if err != nil {
				return nil, err
			}
			v.vals = append(v.vals, child)
		}
		_, err := dec.Token()
		return v, err
	case string:
		return &value{kind: 's', str: t}, nil
	case json.Number:
		return &value{kind: 'n', str: t.String()}, nil
	case bool:
		return &value{kind: 'b', str: strconv.FormatBool(t)}, nil
	case nil:
		return &value{kind: 'z'}, nil
	}
	return nil, fmt.Errorf("unexpected token %v", tok)
}

func (v *value) walk(m Masks, key string) *value {
	if key != "" && VolatileKeys[key] && v.kind != 'z' {
		return &value{kind: 's', str: "<" + key + ">"}
	}
	switch v.kind {
	case 'o':
		out := &value{kind: 'o', keys: v.keys}
		for i, c := range v.vals {
			out.vals = append(out.vals, c.walk(m, v.keys[i]))
		}
		return out
	case 'a':
		out := &value{kind: 'a'}
		for _, c := range v.vals {
			out.vals = append(out.vals, c.walk(m, ""))
		}
		return out
	case 's':
		return &value{kind: 's', str: m.String(v.str)}
	}
	return v
}

func (v *value) encode() []byte {
	var b bytes.Buffer
	v.write(&b)
	return b.Bytes()
}

func (v *value) write(b *bytes.Buffer) {
	switch v.kind {
	case 'o':
		b.WriteByte('{')
		for i, k := range v.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, k)
			b.WriteByte(':')
			v.vals[i].write(b)
		}
		b.WriteByte('}')
	case 'a':
		b.WriteByte('[')
		for i, c := range v.vals {
			if i > 0 {
				b.WriteByte(',')
			}
			c.write(b)
		}
		b.WriteByte(']')
	case 's':
		writeString(b, v.str)
	case 'z':
		b.WriteString("null")
	default:
		b.WriteString(v.str)
	}
}

func writeString(b *bytes.Buffer, s string) {
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b.Truncate(b.Len() - 1)
}

func short(v *value) string {
	s := string(v.encode())
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// diff returns "" when equal, else the path and the two values.
func (v *value) diff(o *value, path string, ordered bool) string {
	if v.kind != o.kind {
		return fmt.Sprintf("%s: %s != %s", path, short(v), short(o))
	}
	switch v.kind {
	case 'o':
		if len(v.keys) != len(o.keys) {
			return fmt.Sprintf("%s: keys %q != %q", path, v.keys, o.keys)
		}
		for i, k := range v.keys {
			j := i
			if !ordered || o.keys[i] != k {
				if ordered {
					return fmt.Sprintf("%s: key order %q != %q", path, v.keys, o.keys)
				}
				j = -1
				for x, ok := range o.keys {
					if ok == k {
						j = x
						break
					}
				}
				if j < 0 {
					return fmt.Sprintf("%s: key %q missing on the right (%q)", path, k, o.keys)
				}
			}
			if d := v.vals[i].diff(o.vals[j], path+"."+k, ordered); d != "" {
				return d
			}
		}
	case 'a':
		if len(v.vals) != len(o.vals) {
			return fmt.Sprintf("%s: %d elements != %d", path, len(v.vals), len(o.vals))
		}
		for i := range v.vals {
			if d := v.vals[i].diff(o.vals[i], fmt.Sprintf("%s[%d]", path, i), ordered); d != "" {
				return d
			}
		}
	default:
		if v.str != o.str {
			return fmt.Sprintf("%s: %s != %s", path, short(v), short(o))
		}
	}
	return ""
}
