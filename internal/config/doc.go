// Package config reads and writes config.json files: the user's settings under the
// home directory and each session's runtime config. Documents are kept as raw JSON
// objects so that keys this program does not know about, and the order of all keys,
// survive a read-modify-write.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Doc is a JSON object held as raw bytes. Setting an existing key replaces its value
// in place; setting a new key appends it; deleting removes it. The zero value is not
// usable; use NewDoc or ParseDoc.
type Doc struct {
	raw []byte
}

// NewDoc returns an empty object.
func NewDoc() *Doc { return &Doc{raw: []byte("{}")} }

// ParseDoc validates raw as a JSON object and wraps a copy of it.
func ParseDoc(raw []byte) (*Doc, error) {
	if !json.Valid(raw) {
		return nil, errors.New("not valid JSON")
	}
	r := gjson.ParseBytes(raw)
	if !r.IsObject() {
		return nil, fmt.Errorf("must hold a JSON object ({...}), not %s", kind(r))
	}
	return &Doc{raw: bytes.Clone(bytes.TrimSpace(raw))}, nil
}

func kind(r gjson.Result) string {
	switch {
	case r.IsArray():
		return "array"
	case r.Type == gjson.String:
		return "string"
	case r.Type == gjson.Number:
		return "number"
	case r.Type == gjson.True || r.Type == gjson.False:
		return "bool"
	default:
		return "null"
	}
}

// Bytes returns the raw object. The caller must not modify it.
func (d *Doc) Bytes() []byte { return d.raw }

// Clone returns an independent copy.
func (d *Doc) Clone() *Doc { return &Doc{raw: bytes.Clone(d.raw)} }

// Path escapes each element for gjson/sjson and joins them into one path.
func Path(elem ...string) string {
	var b bytes.Buffer
	for i, e := range elem {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(gjson.Escape(e))
	}
	return b.String()
}

// Get returns the value at the top-level key.
func (d *Doc) Get(key string) gjson.Result { return d.GetPath(Path(key)) }

// GetPath returns the value at a gjson path (see Path).
func (d *Doc) GetPath(path string) gjson.Result { return gjson.GetBytes(d.raw, path) }

// Has reports whether the top-level key is present (with any value, null included).
func (d *Doc) Has(key string) bool { return d.Get(key).Exists() }

// String returns the key's value when it is a string, else "".
func (d *Doc) String(key string) string {
	if r := d.Get(key); r.Type == gjson.String {
		return r.Str
	}
	return ""
}

// Set sets the top-level key to v, encoded with encoding/json.
func (d *Doc) Set(key string, v any) error { return d.SetPath(Path(key), v) }

// SetPath sets the value at a path to v.
func (d *Doc) SetPath(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return d.SetRawPath(path, raw)
}

// SetRaw sets the top-level key to the raw JSON value.
func (d *Doc) SetRaw(key string, raw []byte) error { return d.SetRawPath(Path(key), raw) }

// SetRawPath sets the value at a path to the raw JSON value.
func (d *Doc) SetRawPath(path string, raw []byte) error {
	if !json.Valid(raw) {
		return fmt.Errorf("config: invalid JSON for %s", path)
	}
	out, err := sjson.SetRawBytes(d.raw, path, raw)
	if err != nil {
		return err
	}
	d.raw = out
	return nil
}

// Delete removes the top-level key; a missing key is not an error.
func (d *Doc) Delete(key string) { d.DeletePath(Path(key)) }

// DeletePath removes the value at a path.
func (d *Doc) DeletePath(path string) {
	if out, err := sjson.DeleteBytes(d.raw, path); err == nil {
		d.raw = out
	}
}

// Keys returns the top-level keys in document order.
func (d *Doc) Keys() []string {
	var keys []string
	gjson.ParseBytes(d.raw).ForEach(func(k, _ gjson.Result) bool {
		keys = append(keys, k.Str)
		return true
	})
	return keys
}

// Update sets every key of src on d, in src's order: existing keys keep their
// position, new ones are appended.
func (d *Doc) Update(src *Doc) error {
	var err error
	gjson.ParseBytes(src.raw).ForEach(func(k, v gjson.Result) bool {
		err = d.SetRaw(k.Str, []byte(v.Raw))
		return err == nil
	})
	return err
}

// SetDefault sets key to v only when the key is absent.
func (d *Doc) SetDefault(key string, v any) error {
	if d.Has(key) {
		return nil
	}
	return d.Set(key, v)
}

// truthy reports whether a JSON value counts as set: not missing, null, false, 0,
// "", {} or [].
func truthy(r gjson.Result) bool {
	switch r.Type {
	case gjson.Null:
		return false
	case gjson.False:
		return false
	case gjson.Number:
		return r.Num != 0
	case gjson.String:
		return r.Str != ""
	case gjson.JSON:
		empty := true
		r.ForEach(func(_, _ gjson.Result) bool { empty = false; return false })
		return !empty
	}
	return true
}
