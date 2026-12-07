package config

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

// ProviderSettings are the settings that belong to a provider; they are dropped
// when the default provider changes to a different service.
var ProviderSettings = []string{"model", "api_base", "auth", "api_key_env", "request_extra", "context_window",
	"max_output_tokens", "model_options", "service_tier"}

// ConnectionSettings are the flat settings a saved connection profile holds.
var ConnectionSettings = append([]string{"provider", "gateway", "reasoning_effort"}, ProviderSettings...)

// Error is a refused change to the connections, with the HTTP status it maps to.
type Error struct {
	Msg    string
	Status int
}

func (e *Error) Error() string { return e.Msg }

func require(ok bool, msg string, status ...int) error {
	if ok {
		return nil
	}
	s := 400
	if len(status) > 0 {
		s = status[0]
	}
	return &Error{msg, s}
}

// NewConnectionID makes the id of a new connection profile: 12 hex digits.
var NewConnectionID = func() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// SyncConnection copies the flat connection settings into the active profile, so
// that writers that only know the flat settings keep the profile in step.
func SyncConnection(d *Doc) error {
	cid := d.String("active_connection")
	if cid == "" {
		return nil
	}
	if !d.Get("connections").IsObject() || !d.GetPath(Path("connections", cid)).IsObject() {
		return nil
	}
	return d.SetRawPath(Path("connections", cid, "config"), ConfigOf(d).Bytes())
}

// ConfigOf returns the connection settings present in d, in ConnectionSettings order.
func ConfigOf(d *Doc) *Doc {
	out := NewDoc()
	for _, k := range ConnectionSettings {
		if v := d.Get(k); v.Exists() {
			_ = out.SetRaw(k, []byte(v.Raw))
		}
	}
	return out
}

// Identity is what makes two connection configs the same connection.
type Identity struct {
	Provider, APIBase, APIKeyEnv, Auth string
	// Gateway is the raw "gateway" value, "" when absent or null.
	Gateway string
}

// IdentityOf returns the identity of a connection config, filling in the provider's defaults.
func IdentityOf(cfg *Doc) Identity {
	name := orString(cfg.Get("provider"), ProviderResponses)
	def := DefaultsOf(name)
	base := strings.TrimRight(orString(cfg.Get("api_base"), def.APIBase), "/")
	mode := orString(cfg.Get("auth"), "auto")
	if mode == "auto" && (name != ProviderResponses || base != strings.TrimRight(def.APIBase, "/")) {
		mode = "api_key"
	}
	gw := cfg.Get("gateway")
	g := ""
	if gw.Exists() && gw.Type != gjson.Null {
		g = gw.Raw
	}
	return Identity{name, base, orString(cfg.Get("api_key_env"), def.APIKeyEnv), mode, g}
}

// orString returns r's text when r is set (see truthy), else def.
func orString(r gjson.Result, def string) string {
	if !truthy(r) {
		return def
	}
	if r.Type == gjson.String {
		return r.Str
	}
	return r.Raw
}

// Label names a connection config for display.
func Label(cfg *Doc) string {
	if cfg.String("provider") == ProviderCopilot {
		return "GitHub Copilot"
	}
	if truthy(cfg.Get("gateway")) {
		return "Gateway"
	}
	id := IdentityOf(cfg)
	if found := ServiceOf(id.Provider, id.APIBase); found != "" {
		s, _ := ServiceByID(found)
		if id.APIKeyEnv == IdentityOf(presetConfig(s)).APIKeyEnv {
			return s.Label
		}
	}
	return "Current connection"
}

func presetConfig(s Service) *Doc {
	d := NewDoc()
	_ = d.Set("provider", s.Provider)
	if s.APIKeyEnv != "" {
		_ = d.Set("api_key_env", s.APIKeyEnv)
	}
	if s.APIBase != "" {
		_ = d.Set("api_base", s.APIBase)
	}
	if s.Auth != "" {
		_ = d.Set("auth", s.Auth)
	}
	return d
}

// Materialize returns a copy of the settings with the flat connection saved as a
// profile under "connections" and marked active when no valid active profile
// exists. Only an explicit write should store the result.
func Materialize(settings *Doc) (*Doc, error) {
	d := settings.Clone()
	if !d.Has("connections") {
		_ = d.SetRaw("connections", []byte("{}"))
	}
	profiles := d.Get("connections")
	n := 0
	valid := profiles.IsObject()
	if valid {
		profiles.ForEach(func(_, p gjson.Result) bool {
			n++
			if !p.IsObject() || p.Get("name").Type != gjson.String || !p.Get("config").IsObject() {
				valid = false
			}
			return true
		})
	}
	if err := require(profiles.IsObject() && n <= 100, "Invalid connection profiles."); err != nil {
		return nil, err
	}
	if err := require(valid, "Each saved connection needs an ID, a name and a configuration object."); err != nil {
		return nil, err
	}
	cid := d.String("active_connection")
	if cid == "" || !d.GetPath(Path("connections", cid)).Exists() {
		if err := require(n < 100, "Choose an active connection in config.json before adding another."); err != nil {
			return nil, err
		}
		cid = "current"
		if d.GetPath(Path("connections", cid)).Exists() {
			cid = NewConnectionID()
		}
		if err := addProfile(d, cid, ConfigOf(d)); err != nil {
			return nil, err
		}
		_ = d.Set("active_connection", cid)
	}
	return d, SyncConnection(d)
}

func addProfile(d *Doc, cid string, cfg *Doc) error {
	p := NewDoc()
	_ = p.Set("name", Label(cfg))
	_ = p.SetRaw("config", cfg.Bytes())
	return d.SetRawPath(Path("connections", cid), p.Bytes())
}

// Activate makes profile cid the active connection: the flat connection settings
// are replaced by the profile's config.
func Activate(d *Doc, cid string) error {
	if err := require(d.GetPath(Path("connections", cid)).Exists(), "Connection not found.", 404); err != nil {
		return err
	}
	// Only the outgoing profile is synced; the incoming one already is.
	if cid != d.String("active_connection") {
		if err := SyncConnection(d); err != nil {
			return err
		}
	}
	for _, k := range ConnectionSettings {
		d.Delete(k)
	}
	cfg, err := ParseDoc([]byte(d.GetPath(Path("connections", cid, "config")).Raw))
	if err != nil {
		return err
	}
	if err := d.Update(cfg); err != nil {
		return err
	}
	if err := d.SetDefault("provider", ProviderResponses); err != nil {
		return err
	}
	return d.Set("active_connection", cid)
}

// SwitchProvider makes provider name, with the preset keys in extra (null values
// skipped), the connection of new sessions. An existing profile with the same
// identity is reused, else one is added. It returns the new settings and, when the
// identity changed, the provider settings that were dropped.
func SwitchProvider(settings *Doc, name string, extra *Doc) (*Doc, []string, error) {
	d, err := Materialize(settings)
	if err != nil {
		return nil, nil, err
	}
	cfg := NewDoc()
	_ = cfg.Set("provider", name)
	var extraKeys []string
	gjson.ParseBytes(extra.Bytes()).ForEach(func(k, v gjson.Result) bool {
		extraKeys = append(extraKeys, k.Str)
		if v.Type != gjson.Null {
			_ = cfg.SetRaw(k.Str, []byte(v.Raw))
		}
		return true
	})
	var dropped []string
	if IdentityOf(cfg) != IdentityOf(ConfigOf(d)) {
		for _, k := range ProviderSettings {
			if d.Has(k) && !slices.Contains(extraKeys, k) {
				dropped = append(dropped, k)
			}
		}
	}
	found := ""
	want := IdentityOf(cfg)
	d.Get("connections").ForEach(func(k, p gjson.Result) bool {
		c, err := ParseDoc([]byte(p.Get("config").Raw))
		if err == nil && IdentityOf(c) == want {
			found = k.Str
			return false
		}
		return true
	})
	if found == "" {
		found = NewConnectionID()
		if err := addProfile(d, found, cfg); err != nil {
			return nil, nil, err
		}
	}
	if err := Activate(d, found); err != nil {
		return nil, nil, err
	}
	return d, dropped, nil
}

// SetDefaultProvider runs SwitchProvider on the settings file under its lock. The
// result is written as SwitchProvider leaves it: the new profile keeps the key
// order of extra.
func SetDefaultProvider(name string, extra *Doc) ([]string, error) {
	var dropped []string
	err := home.WithLock(home.ConfigLockPath(), func() error {
		d, err := ReadSettings()
		if err != nil {
			return err
		}
		updated, dr, err := SwitchProvider(d, name, extra)
		if err != nil {
			return err
		}
		dropped = dr
		return WriteSettings(updated)
	})
	return dropped, err
}
