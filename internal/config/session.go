package config

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

//go:embed default_config.json
var defaultConfig []byte

// DefaultConfig returns the runtime defaults of a session config, with their key
// order and the "_doc" descriptions.
func DefaultConfig() *Doc { return &Doc{raw: append([]byte(nil), defaultConfig...)} }

// DefaultConfigBytes returns the defaults as they are written to a session without
// a config.json.
func DefaultConfigBytes() []byte { return append([]byte(nil), defaultConfig...) }

// Merge returns the defaults overlaid with user: keys of the defaults stay in
// their order with user's values, and keys only in user follow in user's order.
// Values are replaced whole; nested objects are not merged.
func Merge(defaults, user *Doc) (*Doc, error) {
	out := defaults.Clone()
	if err := out.Update(user); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateSessionConfig checks the parts of a session config that must have a
// given type for the runtime to start with it.
func ValidateSessionConfig(d *Doc) error {
	if p := d.Get("progress_updates"); p.Exists() && p.Type != gjson.True && p.Type != gjson.False {
		return errors.New("progress_updates must be true or false")
	}
	if c := d.Get("compaction"); c.Exists() && c.Type != gjson.Null && !c.IsObject() {
		return errors.New("compaction must be an object")
	}
	return nil
}

// LoadSessionConfig reads a session's config.json and returns it merged over the
// defaults. A missing file is created holding the defaults. The returned raw bytes
// are the file as read, for change detection.
func LoadSessionConfig(path string) (merged *Doc, raw []byte, err error) {
	raw, err = os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err = home.WriteFile(path, defaultConfig, home.ModeFile); err != nil {
			return nil, nil, err
		}
		raw = DefaultConfigBytes()
	} else if err != nil {
		return nil, nil, err
	}
	user, err := ParseDoc(raw)
	if err != nil {
		return nil, raw, fmt.Errorf("config.json: %w", err)
	}
	if err := ValidateSessionConfig(user); err != nil {
		return nil, raw, fmt.Errorf("config.json: %w", err)
	}
	merged, err = Merge(DefaultConfig(), user)
	return merged, raw, err
}

// WriteSessionConfig writes a session's config.json as new sessions get it, with
// non-ASCII characters escaped.
func WriteSessionConfig(path string, d *Doc) error {
	out, err := home.FormatJSON(d.Bytes(), true)
	if err != nil {
		return err
	}
	return home.WriteFile(path, out, home.ModeFile)
}
