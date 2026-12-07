package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/home"
)

// SettingsError reports a config.json that exists but cannot be used. Nothing
// should go on as if the settings were the defaults, or write over the file.
type SettingsError struct {
	Path string
	Msg  string
}

func (e *SettingsError) Error() string { return e.Path + " " + e.Msg }

// SettingsPath is the user's settings file.
func SettingsPath() string { return home.ConfigPath() }

// ReadSettings reads the user's settings: an empty object when there is no file,
// a *SettingsError when the file is unreadable or not a JSON object.
func ReadSettings() (*Doc, error) { return readSettings(SettingsPath()) }

func readSettings(path string) (*Doc, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return NewDoc(), nil
	}
	if err != nil {
		return nil, &SettingsError{path, fmt.Sprintf("cannot be read (%v).", err)}
	}
	if !utf8.Valid(raw) {
		return nil, &SettingsError{path, "cannot be read (not UTF-8)."}
	}
	d, err := ParseDoc(raw)
	if err != nil {
		return nil, &SettingsError{path, fmt.Sprintf("is not usable: %v. Fix it, or move the file away to start from the defaults.", err)}
	}
	return d, nil
}

// LoadSettings returns the settings, or an empty object when the file cannot be used.
func LoadSettings() *Doc {
	d, err := ReadSettings()
	if err != nil {
		return NewDoc()
	}
	return d
}

// WriteSettings replaces config.json atomically.
func WriteSettings(d *Doc) error {
	_, err := home.WriteJSON(SettingsPath(), d.Bytes(), home.ModeFile)
	return err
}

// UpdateSettings runs a read-modify-write of config.json under config.lock, which
// serialises writers across processes. fn's changes are written only when it
// returns nil; the active connection profile is brought in step with the flat
// settings before writing.
func UpdateSettings(fn func(*Doc) error) error {
	return home.WithLock(home.ConfigLockPath(), func() error {
		d, err := ReadSettings()
		if err != nil {
			return err
		}
		if err := fn(d); err != nil {
			return err
		}
		if err := SyncConnection(d); err != nil {
			return err
		}
		return WriteSettings(d)
	})
}

// SaveSetting sets one key of the settings.
func SaveSetting(key string, v any) error {
	return UpdateSettings(func(d *Doc) error { return d.Set(key, v) })
}

// Gateway returns the "gateway" setting when it is an object with an api_base.
func Gateway(d *Doc) (*Doc, bool) {
	gw := d.Get("gateway")
	if !gw.IsObject() || !truthy(gw.Get("api_base")) {
		return nil, false
	}
	g, err := ParseDoc([]byte(gw.Raw))
	return g, err == nil
}
