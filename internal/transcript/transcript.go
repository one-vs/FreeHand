// Package transcript stores a session's transcript.json: {"items": [...]} with each
// item kept as the raw JSON of the provider's native format. Items are never decoded
// into typed structures; fields are read with gjson and new items are built with
// sjson, so fields this program does not know survive every load and save.
package transcript

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

// Items is a transcript: one raw JSON object per element.
type Items []json.RawMessage

// SHA returns the hex sha256 of data.
func SHA(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// Parse reads the items of a transcript document: {"items": [...]} or a bare
// array, each element a JSON object. The returned items do not alias raw.
func Parse(raw []byte) (Items, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, errors.New("not valid JSON")
	}
	doc := gjson.ParseBytes(raw)
	arr := doc
	if doc.IsObject() {
		arr = doc.Get("items")
	}
	if !arr.IsArray() {
		return nil, errors.New(`expected {"items": [ {...}, ... ]}`)
	}
	items := Items{}
	var err error
	arr.ForEach(func(_, v gjson.Result) bool {
		if !v.IsObject() {
			err = errors.New(`expected {"items": [ {...}, ... ]}`)
			return false
		}
		items = append(items, json.RawMessage(bytes.Clone([]byte(v.Raw))))
		return true
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// Encode returns the file contents for items: {"items": [...]} laid out like every
// JSON file under the home directory (home.FormatJSON), ending with a newline.
func Encode(items Items) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"items":[`)
	for i, it := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		if !gjson.ValidBytes(it) || !gjson.ParseBytes(it).IsObject() {
			return nil, fmt.Errorf("transcript: item %d is not a JSON object", i)
		}
		b.Write(it)
	}
	b.WriteString(`]}`)
	return home.FormatJSON(b.Bytes(), false)
}

// Load reads and parses a transcript file, returning its items and the sha256 of
// the bytes read.
func Load(path string) (Items, string, error) {
	raw, err := home.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	items, err := Parse(raw)
	if err != nil {
		return nil, SHA(raw), fmt.Errorf("%s: %w", path, err)
	}
	return items, SHA(raw), nil
}

// Save writes items to path atomically (tmp, fsync, rename), so the file on disk is
// always valid JSON, and returns the sha256 of the bytes written and their count.
func Save(path string, items Items) (sha string, size int, err error) {
	out, err := Encode(items)
	if err != nil {
		return "", 0, err
	}
	if err := home.WriteFile(path, out, home.ModeFile); err != nil {
		return "", 0, err
	}
	return SHA(out), len(out), nil
}

// File tracks one session's transcript.json and its last accepted copy.
type File struct {
	Path     string // transcript.json
	LastGood string // copy of the last transcript the API accepted
	// SHA is the sha256 of the bytes last written or adopted; a file with another
	// hash has been edited by someone else.
	SHA string
	// SavedLen is the number of items in the file last written.
	SavedLen int
	// SavedBytes is the size of the file last written.
	SavedBytes int
}

// ForSession returns the File of a session directory.
func ForSession(s home.Session) *File {
	return &File{Path: s.Transcript(), LastGood: s.LastGood()}
}

// Save writes items. With good set the written file also becomes the last good
// copy (callers pass false for a transcript the API has not yet accepted).
func (f *File) Save(items Items, good bool) error {
	out, err := Encode(items)
	if err != nil {
		return err
	}
	if err := home.WriteFile(f.Path, out, home.ModeFile); err != nil {
		return err
	}
	f.SHA, f.SavedLen, f.SavedBytes = SHA(out), len(items), len(out)
	if good {
		return home.WriteFile(f.LastGood, out, home.ModeFile)
	}
	return nil
}

// Load reads the transcript on start; when it cannot be parsed the last good copy
// is used and SHA is cleared, so the broken file counts as edited later.
// A missing transcript yields no items and no error.
func (f *File) Load() (Items, error) {
	raw, err := home.ReadFile(f.Path)
	if errors.Is(err, fs.ErrNotExist) {
		f.SHA, f.SavedLen = "", 0
		return Items{}, nil
	}
	if err != nil {
		return nil, err
	}
	items, perr := Parse(raw)
	if perr == nil {
		f.SHA, f.SavedLen, f.SavedBytes = SHA(raw), len(items), len(raw)
		return items, nil
	}
	items, err = f.LoadLastGood()
	if err != nil {
		return nil, fmt.Errorf("%s: %v; last good copy: %w", f.Path, perr, err)
	}
	f.SHA, f.SavedLen = "", len(items)
	return items, nil
}

// LoadLastGood returns the items of the last accepted transcript.
func (f *File) LoadLastGood() (Items, error) {
	items, _, err := Load(f.LastGood)
	return items, err
}

// Edit is a change to transcript.json made by someone other than this File.
type Edit struct {
	Items Items  // the edited items; nil when the file could not be parsed
	Err   error  // why the edited file could not be used
	Raw   []byte // the file as read
}

// CheckEdited reports an edit: the file's hash differs from SHA. The new hash is
// adopted either way, so an unusable edit is reported once. A missing file is not
// an edit.
func (f *File) CheckEdited() (*Edit, error) {
	raw, err := home.ReadFile(f.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sum := SHA(raw)
	if sum == f.SHA {
		return nil, nil
	}
	f.SHA = sum
	items, perr := Parse(raw)
	if perr != nil {
		return &Edit{Err: perr, Raw: raw}, nil
	}
	return &Edit{Items: items, Raw: raw}, nil
}
