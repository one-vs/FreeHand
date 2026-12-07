package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

var fixtures = filepath.Join("..", "..", "testdata", "compat", "config")

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func setHome(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	t.Setenv(home.EnvHome, h)
	return h
}

func readBack(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(SettingsPath())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustDoc(t *testing.T, raw string) *Doc {
	t.Helper()
	d, err := ParseDoc([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSettingsRoundTripByteForByte(t *testing.T) {
	for _, name := range []string{"settings.json", "settings_switched.json", "default_config.json", "session_merged.json"} {
		setHome(t)
		want := fixture(t, name)
		if err := os.WriteFile(SettingsPath(), want, 0o644); err != nil {
			t.Fatal(err)
		}
		d, err := ReadSettings()
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteSettings(d); err != nil {
			t.Fatal(err)
		}
		if got := readBack(t); !bytes.Equal(got, want) {
			t.Errorf("%s round trip differs:\n%s", name, got)
		}
	}
}

// The same sequence of edits produces the same file: unknown keys kept, new keys
// appended, the flat connection saved as profile "current".
func TestSettingsEditsMatchFixture(t *testing.T) {
	setHome(t)
	initial := mustDoc(t, `{"model":"gpt-6.1-sol","reasoning_effort":"xhigh","theme":"dark",
		"unknown_future_key":{"nested":[1,2.5,"ü"]},"compaction":{"enabled":false}}`)
	if err := WriteSettings(initial); err != nil {
		t.Fatal(err)
	}
	if err := SaveSetting("provider", ProviderResponses); err != nil {
		t.Fatal(err)
	}
	d, err := Materialize(LoadSettings())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteSettings(d); err != nil {
		t.Fatal(err)
	}
	if got, want := readBack(t), fixture(t, "settings.json"); !bytes.Equal(got, want) {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestSetDefaultProviderMatchesFixture(t *testing.T) {
	setHome(t)
	if err := os.WriteFile(SettingsPath(), fixture(t, "settings.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := NewConnectionID
	NewConnectionID = func() string { return "b42788e1c54e" }
	defer func() { NewConnectionID = old }()
	extra, err := ServiceSettings("deepseek", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := SetDefaultProvider(ProviderChat, extra)
	if err != nil {
		t.Fatal(err)
	}
	if len(dropped) != 0 {
		t.Errorf("dropped %v", dropped)
	}
	if got, want := readBack(t), fixture(t, "settings_switched.json"); !bytes.Equal(got, want) {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	// Switching back reuses the saved profile instead of adding one.
	d := LoadSettings()
	back, dropped, err := SwitchProvider(d, ProviderResponses, NewDoc())
	if err != nil {
		t.Fatal(err)
	}
	if back.String("active_connection") != "current" || back.String("model") != "gpt-6.1-sol" {
		t.Fatalf("switch back: %s", back.Bytes())
	}
	if !reflect.DeepEqual(dropped, []string{"model", "api_base", "api_key_env"}) {
		t.Errorf("dropped %v", dropped)
	}
}

func TestReadSettingsErrors(t *testing.T) {
	setHome(t)
	d, err := ReadSettings()
	if err != nil || string(d.Bytes()) != "{}" {
		t.Fatalf("missing file: %s %v", d.Bytes(), err)
	}
	for _, bad := range []string{"{", "[1]", `"x"`} {
		_ = os.WriteFile(SettingsPath(), []byte(bad), 0o644)
		var se *SettingsError
		if _, err := ReadSettings(); !errors.As(err, &se) {
			t.Errorf("%q: %v, want SettingsError", bad, err)
		}
		if string(LoadSettings().Bytes()) != "{}" {
			t.Errorf("%q: LoadSettings not empty", bad)
		}
		if err := SaveSetting("k", 1); err == nil {
			t.Errorf("%q: SaveSetting wrote over an unusable file", bad)
		}
	}
}

func TestUpdateSettingsConcurrent(t *testing.T) {
	setHome(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				err := UpdateSettings(func(d *Doc) error {
					return d.Set("n", d.Get("n").Int()+1)
				})
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if n := LoadSettings().Get("n").Int(); n != 80 {
		t.Fatalf("n = %d, want 80", n)
	}
}

func TestDefaultConfigMatchesFixture(t *testing.T) {
	if !bytes.Equal(DefaultConfigBytes(), fixture(t, "default_config.json")) {
		t.Fatal("embedded defaults differ from fixture")
	}
	d := DefaultConfig()
	if d.String("provider") != ProviderResponses || d.Get("bash_timeout_s").Int() != 120 || !d.Has("_doc") {
		t.Fatalf("defaults: %v", d.Keys()[:5])
	}
}

func TestMergeMatchesFixture(t *testing.T) {
	user, err := ParseDoc(fixture(t, "session_user.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := Merge(DefaultConfig(), user)
	if err != nil {
		t.Fatal(err)
	}
	got, err := home.FormatJSON(m.Bytes(), false)
	if err != nil {
		t.Fatal(err)
	}
	if want := fixture(t, "session_merged.json"); !bytes.Equal(got, want) {
		t.Fatalf("got\n%s", got)
	}
}

func TestSessionConfigReadWrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	// A missing file is created with the defaults.
	m, raw, err := LoadSessionConfig(p)
	if err != nil || !bytes.Equal(raw, fixture(t, "default_config.json")) || m.String("model") != "gpt-6-astra" {
		t.Fatalf("defaults: %v", err)
	}
	// A session config is written with non-ASCII escaped, byte-equal to the fixture.
	user, _ := ParseDoc(fixture(t, "session_user.json"))
	if err := WriteSessionConfig(p, user); err != nil {
		t.Fatal(err)
	}
	disk, _ := os.ReadFile(p)
	if !bytes.Equal(disk, fixture(t, "session_user.json")) {
		t.Fatalf("got\n%s", disk)
	}
	m, _, err = LoadSessionConfig(p)
	if err != nil || m.String("provider") != ProviderAnthropic || m.String("extra_key") != "ü" {
		t.Fatalf("merged: %v %s", err, m.Bytes())
	}
	_ = os.WriteFile(p, []byte(`{"progress_updates": 1}`), 0o644)
	if _, _, err := LoadSessionConfig(p); err == nil {
		t.Fatal("non-bool progress_updates accepted")
	}
}

func TestDocKeysNeedingEscapes(t *testing.T) {
	d := NewDoc()
	for i, k := range []string{"a.b", "123", "x*y", "q?", "#", "@p", `back\slash`, "p|q", ""} {
		if err := d.Set(k, i); err != nil {
			t.Fatal(k, err)
		}
		if got := d.Get(k).Int(); got != int64(i) {
			t.Errorf("key %q: got %d", k, got)
		}
	}
	var m map[string]int
	if err := json.Unmarshal(d.Bytes(), &m); err != nil || len(m) != 9 {
		t.Fatalf("%s: %v", d.Bytes(), err)
	}
	if err := d.SetRawPath(Path("conn", "123", "config"), []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if !d.GetPath(Path("conn", "123")).IsObject() {
		t.Fatalf("numeric id became an array: %s", d.Bytes())
	}
	d.Delete("a.b")
	if d.Has("a.b") || d.Keys()[0] != "123" {
		t.Fatalf("delete: %v", d.Keys())
	}
}

func TestServicesMatchFixture(t *testing.T) {
	var want map[string]map[string]any
	if err := json.Unmarshal(fixture(t, "services.json"), &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(Services) {
		t.Fatalf("%d services, fixture has %d", len(Services), len(want))
	}
	for _, s := range Services {
		got := map[string]any{"label": s.Label, "provider": s.Provider}
		for k, v := range map[string]string{"api_key_env": s.APIKeyEnv, "api_base": s.APIBase, "region": s.Region,
			"model": s.Model, "auth": s.Auth} {
			if v != "" {
				got[k] = v
			}
		}
		if s.Deployment {
			got["deployment"] = true
		}
		if !reflect.DeepEqual(got, want[s.ID]) {
			t.Errorf("%s:\n got %v\nwant %v", s.ID, got, want[s.ID])
		}
	}
	var places map[string]string
	_ = json.Unmarshal(fixture(t, "places.json"), &places)
	for name, p := range Places {
		if places[name] != p.Pattern {
			t.Errorf("place %s: %q != %q", name, p.Pattern, places[name])
		}
	}
}

func TestServiceAddresses(t *testing.T) {
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_DEFAULT_REGION", "")
	s, err := ServiceSettings("bedrock", nil, "")
	if err != nil || string(s.Bytes()) != `{"api_base":"https://bedrock-runtime.eu-west-1.amazonaws.com/anthropic","api_key_env":"AWS_BEARER_TOKEN_BEDROCK","model":"global.anthropic.claude-opus-5-5"}` {
		t.Fatalf("bedrock: %s %v", s.Bytes(), err)
	}
	if got := ServiceOf(ProviderAnthropic, "https://bedrock-runtime.eu-west-1.amazonaws.com/anthropic/"); got != "bedrock" {
		t.Errorf("ServiceOf bedrock = %q", got)
	}
	if got := ServiceOf(ProviderAnthropic, "https://evil.example/x.amazonaws.com/anthropic"); got != "" {
		t.Errorf("ServiceOf foreign = %q", got)
	}
	if got := ServiceOf(ProviderResponses, "https://api.openai.com/v1"); got != "openai" {
		t.Errorf("ServiceOf openai = %q", got)
	}
	if _, err := ServiceSettings("azure", nil, ""); err == nil {
		t.Error("azure without a resource accepted")
	}
	if _, err := ServiceSettings("azure", map[string]string{"resource": "evil.com/x"}, ""); err == nil {
		t.Error("azure with a host-moving resource accepted")
	}
	a, err := ServiceSettings("azure", map[string]string{"resource": "my-res"}, "dep1")
	if err != nil || a.String("model") != "dep1" || a.String("api_base") != "https://my-res.openai.azure.com/openai/v1" {
		t.Fatalf("azure: %s %v", a.Bytes(), err)
	}
	if s, _ := ServiceSettings("openai", nil, ""); string(s.Bytes()) != "{}" {
		t.Errorf("openai settings: %s", s.Bytes())
	}
}

func TestLabels(t *testing.T) {
	for raw, want := range map[string]string{
		`{"provider":"copilot"}`:              "GitHub Copilot",
		`{"gateway":{"api_base":"http://x"}}`: "Gateway",
		`{"provider":"openai-chat","api_base":"https://api.deepseek.com/v1","api_key_env":"DEEPSEEK_API_KEY"}`: "DeepSeek",
		`{"provider":"openai-chat","api_base":"https://api.deepseek.com/v1","api_key_env":"OTHER"}`:            "Current connection",
		`{}`: "OpenAI",
	} {
		if got := Label(mustDoc(t, raw)); got != want {
			t.Errorf("Label(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestMaterializeRefusesBadProfiles(t *testing.T) {
	for _, raw := range []string{`{"connections":[]}`, `{"connections":{"a":{"name":1,"config":{}}}}`} {
		var e *Error
		if _, err := Materialize(mustDoc(t, raw)); !errors.As(err, &e) {
			t.Errorf("%s: %v", raw, err)
		}
	}
	var e *Error
	if err := Activate(mustDoc(t, `{"connections":{}}`), "x"); !errors.As(err, &e) || e.Status != 404 {
		t.Errorf("Activate missing: %v", err)
	}
}

// Settings files with CRLF line ends are read; writing them back yields the same
// document with LF line ends.
func TestSettingsCRLFRead(t *testing.T) {
	setHome(t)
	want := fixture(t, "settings.json")
	crlf := bytes.ReplaceAll(want, []byte("\n"), []byte("\r\n"))
	if err := os.WriteFile(SettingsPath(), crlf, 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := ReadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteSettings(d); err != nil {
		t.Fatal(err)
	}
	if got := readBack(t); !bytes.Equal(got, want) {
		t.Fatalf("got\n%q", got)
	}
}
