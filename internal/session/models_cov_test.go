package session

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func modelsFile(t *testing.T) gjson.Result {
	t.Helper()
	raw, err := os.ReadFile(home.ModelsPath())
	if err != nil {
		t.Fatal(err)
	}
	return gjson.ParseBytes(raw)
}

func TestRefreshModelsFromAnAnthropicListing(t *testing.T) {
	isolate(t)
	write(t, home.ModelsPath(), `{"fetched":1,"models":{"other":{"context_window":5},"claude-a":{"pricing":{"input":1}}},"efforts":{"x":{"m":"high"}}}`)
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.URL.Query().Get("limit") != "1000" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Api-Key") != "secret" || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "no key", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-a","display_name":"Claude A","max_input_tokens":200000},{"id":""}]}`))
	})
	got, err := RefreshModels(context.Background(), "secret", url+"/", config.ProviderAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (ListedModel{"claude-a", "Claude A", 200000}) {
		t.Fatalf("listed %+v", got)
	}
	m := modelsFile(t)
	a := m.Get("models.claude-a")
	if a.Get("display_name").String() != "Claude A" || a.Get("context_window").Int() != 200000 ||
		a.Get("visibility").String() != "list" || a.Get("pricing.input").Int() != 1 {
		t.Fatalf("entry merged as %s", a.Raw)
	}
	if m.Get("models.other.context_window").Int() != 5 || m.Get("efforts.x.m").String() != "high" {
		t.Fatalf("other entries or efforts lost: %s", m.Raw)
	}
	if m.Get("fetched").Float() <= 1 || ModelsStale() {
		t.Fatalf("fetched %v, stale %v", m.Get("fetched"), ModelsStale())
	}
	if w := ContextWindow("claude-a", nil); w != 200000 {
		t.Fatalf("ContextWindow after refresh = %d", w)
	}
	if md := ModelMetadata("claude-a"); md.ContextWindow != 200000 {
		t.Fatalf("ModelMetadata = %+v", md)
	}
}

func TestRefreshModelsFromAnOpenAIListingInEitherShape(t *testing.T) {
	isolate(t)
	shape := `{"models":[{"slug":"m1","display_name":"M1","context_window":1000}]}`
	var auth string
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(shape))
	})
	got, err := RefreshModels(context.Background(), "tok", url+"/v1", config.ProviderResponses)
	if err != nil || len(got) != 1 || got[0].ContextWindow != 1000 || auth != "Bearer tok" {
		t.Fatalf("models shape: %+v %v auth=%q", got, err, auth)
	}

	shape = `{"data":[
		{"id":"a","name":"A","context_length":2000},
		{"id":"b","display_name":"B","max_model_len":3000},
		{"id":"c","top_provider":{"context_length":4000}},
		{"id":"d","input_token_limit":5000},
		"not an object",
		{"id":"e"}]}`
	got, err = RefreshModels(context.Background(), "", url+"/v1", config.ProviderChat)
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		t.Fatalf("a request without a token sends %q", auth)
	}
	want := []ListedModel{{"a", "A", 2000}, {"b", "B", 3000}, {"c", "", 4000}, {"d", "", 5000}, {"e", "", 0}}
	if len(got) != len(want) {
		t.Fatalf("data shape: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("model %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	m := modelsFile(t)
	if m.Get("models.m1.context_window").Int() != 1000 || m.Get("models.c.context_window").Int() != 4000 {
		t.Fatalf("the two listings are not merged: %s", m.Raw)
	}
	if m.Get("models.e").Raw != "{}" || m.Get("models.a.visibility").Exists() {
		t.Fatalf("entries: %s", m.Raw)
	}
}

func TestRefreshModelsReportsFailuresAndWritesNothing(t *testing.T) {
	isolate(t)
	for _, c := range []struct {
		name, want string
		h          http.HandlerFunc
	}{
		{"status", "HTTP 503", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) }},
		{"not json", "did not answer with JSON", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>")) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			url := serve(t, c.h)
			for _, prov := range []string{config.ProviderAnthropic, config.ProviderResponses} {
				_, err := RefreshModels(context.Background(), "", url, prov)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("%s: %v", prov, err)
				}
			}
			if _, err := os.Stat(home.ModelsPath()); !os.IsNotExist(err) {
				t.Fatalf("models.json written after a failure: %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	if _, err := RefreshModels(ctx, "", url, config.ProviderResponses); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if _, err := RefreshModels(context.Background(), "", "http://[::1", config.ProviderResponses); err == nil {
		t.Fatal("a malformed address is accepted")
	}
}

func TestModelsCacheOfAMissingOrBrokenFileIsEmptyAndStale(t *testing.T) {
	isolate(t)
	if c := ModelsCache(); c.Raw != "{}" || !ModelsStale() {
		t.Fatalf("missing: %s stale=%v", c.Raw, ModelsStale())
	}
	write(t, home.ModelsPath(), `[1]`)
	if c := ModelsCache(); c.Raw != "{}" {
		t.Fatalf("a list: %s", c.Raw)
	}
	write(t, home.ModelsPath(), `{"fetched":1}`)
	if !ModelsStale() {
		t.Fatal("a listing from 1970 is fresh")
	}
}

func TestSyncCatalogMergesPricesAndWindows(t *testing.T) {
	isolate(t)
	write(t, home.ModelsPath(), `{"models":{"keep":{"display_name":"Kept"}},"efforts":{"old":{}}}`)
	catalog := `{
		"prov": {"models": {
			"vendor/model-x": {"name": "Model X", "limit": {"context": 64000, "output": 8000},
				"cost": {"input": 3, "output": 15, "cache_read": 0.3}},
			"model-y": {"name": "Model Y", "cost": {"input": 1, "output": 2, "cache_write": 1.25}},
			"bad": "not an object",
			"nothing": {}
		}},
		"other": "no models"}`
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(catalog)) })
	n, err := SyncCatalog(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	if n < 3 {
		t.Fatalf("updated %d entries", n)
	}
	m := modelsFile(t)
	for _, slug := range []string{"vendor/model-x", "model-x"} {
		e := m.Get("models." + gjson.Escape(slug))
		if e.Get("display_name").String() != "Model X" || e.Get("pricing.input").Float() != 3e-6 ||
			e.Get("pricing.cached_input").Float() != 0.3e-6 || e.Get("pricing.cache_write").Float() != 3e-6 ||
			e.Get("pricing.output").Float() != 15e-6 {
			t.Fatalf("%s = %s", slug, e.Raw)
		}
	}
	if m.Get("models.model-y.pricing.cache_write").Float() != 1.25e-6 {
		t.Fatalf("model-y = %s", m.Get("models.model-y").Raw)
	}
	if m.Get("models.keep.display_name").String() != "Kept" || m.Get("models.nothing").Exists() {
		t.Fatalf("models: %s", m.Get("models").Raw)
	}
	if !m.Get("catalog_synced").Exists() || m.Get("fetched").Float() != m.Get("catalog_synced").Float() {
		t.Fatalf("times: %s", m.Raw)
	}
	if !m.Get("efforts").IsObject() {
		t.Fatalf("efforts: %s", m.Raw)
	}
	if w := ContextWindow("model-x", nil); w != 64000 {
		t.Fatalf("ContextWindow = %d", w)
	}
}

func TestSyncCatalogWithNothingToDo(t *testing.T) {
	isolate(t)
	writeSettings(t, `{"model_catalog_url": ""}`)
	if n, err := SyncCatalog(context.Background(), ""); n != 0 || err != nil {
		t.Fatalf("an empty catalog address: %d %v", n, err)
	}
	for _, body := range []string{`[1,2]`, `{"p":{"models":{"x":{}}}}`} {
		url := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
		if n, err := SyncCatalog(context.Background(), url); n != 0 || err != nil {
			t.Fatalf("%s: %d %v", body, n, err)
		}
	}
	if _, err := os.Stat(home.ModelsPath()); !os.IsNotExist(err) {
		t.Fatal("models.json written with nothing to sync")
	}
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 404) })
	writeSettings(t, `{"model_catalog_url": "`+url+`"}`)
	if _, err := SyncCatalog(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("the configured address is not used: %v", err)
	}
}

func TestContextWindowFallsBackToTheBuiltInTable(t *testing.T) {
	isolate(t)
	known := gjson.Parse(`{"gpt-6-sol":{"context_window":7}}`)
	if w := ContextWindow("gpt-6-sol", &known); w != 7 {
		t.Fatalf("known first: %d", w)
	}
	if w := ContextWindow("claude-haiku-4-5", nil); w != 200000 {
		t.Fatalf("table: %d", w)
	}
	if w := ContextWindow("no-such-model-anywhere", nil); w != 0 {
		t.Fatalf("unknown: %d", w)
	}
}

func TestGatewayRouteSendsEachFamilyToItsAPI(t *testing.T) {
	gw := gjson.Parse(`{"api_base":"https://gw.example/v1/","api_key_env":"GW_KEY","accounts":["a"]}`)
	for _, c := range []struct{ model, provider, base string }{
		{"claude-opus-5-5", config.ProviderAnthropic, "https://gw.example"},
		{"gemini-4-neon", config.ProviderChat, "https://gw.example/v1"},
		{"gpt-6.1-sol", config.ProviderResponses, "https://gw.example/v1"},
	} {
		r := GatewayRoute(c.model, gw)
		if r.String("provider") != c.provider || r.String("api_base") != c.base || r.String("api_key_env") != "GW_KEY" ||
			r.String("auth") != "api_key" || r.Get("accounts").Raw != `["a"]` {
			t.Fatalf("%s → %s", c.model, r.Bytes())
		}
	}
	own := gjson.Parse(`{"api_base":"https://gw.example/openai","anthropic_api_base":"https://gw.example/claude"}`)
	r := GatewayRoute("claude-x", own)
	if r.String("api_base") != "https://gw.example/claude" || r.Get("api_key_env").Type != gjson.Null ||
		r.Get("accounts").Type != gjson.Null {
		t.Fatalf("own Anthropic address: %s", r.Bytes())
	}
	if r := GatewayRoute("claude-x", gjson.Parse(`{"api_base":"https://gw.example/base"}`)); r.String("api_base") != "https://gw.example/base" {
		t.Fatalf("an address without /v1: %s", r.Bytes())
	}
}

func TestNewConfigThroughAGatewayAndAroundIt(t *testing.T) {
	isolate(t)
	writeSettings(t, `{"gateway":{"api_base":"https://gw.example/v1","api_key_env":"GW_KEY"},"model":"claude-opus-5-5"}`)
	cfg, err := NewConfig(t.TempDir(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.String("provider") != config.ProviderAnthropic || cfg.String("api_base") != "https://gw.example" ||
		cfg.String("api_key_env") != "GW_KEY" || !cfg.Get("gateway").IsObject() {
		t.Fatalf("through the gateway: %s", cfg.Bytes())
	}
	over := config.NewDoc()
	_ = over.Set("provider", config.ProviderChat)
	_ = over.Set("model", "local-model")
	cfg, err = NewConfig(t.TempDir(), true, over)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.String("provider") != config.ProviderChat || cfg.Get("gateway").Type != gjson.Null ||
		cfg.String("model") != "local-model" || cfg.Get("max_turns").Type != gjson.Null ||
		!cfg.Get("progress_updates").Bool() {
		t.Fatalf("a provider named on the command line: %s", cfg.Bytes())
	}
}

func TestTrashMovesTheSessionAndKeepsBothOfTwoWithOneName(t *testing.T) {
	isolate(t)
	d, err := Create(t.TempDir(), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d, "keep.txt"), "x")
	target, err := Trash(d)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(target) != home.TrashPath() || filepath.Base(target) != filepath.Base(d) {
		t.Fatalf("trashed to %s", target)
	}
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Fatal("the session is still in place")
	}
	for _, f := range []string{"keep.txt", TrashedAt} {
		if _, err := os.Stat(filepath.Join(target, f)); err != nil {
			t.Fatalf("%s in the trash: %v", f, err)
		}
	}
	// a second session of the same name goes beside the first
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	second, err := Trash(d)
	if err != nil {
		t.Fatal(err)
	}
	if second == target || !strings.HasPrefix(filepath.Base(second), filepath.Base(d)+"-") {
		t.Fatalf("second trashed to %s", second)
	}
}

func TestTrashIsRefusedWhileATurnHoldsTheSession(t *testing.T) {
	isolate(t)
	d, err := Create(t.TempDir(), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s := home.Session(d)
	if err := os.MkdirAll(s.StateDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := home.TryLock(s.Lock())
	if err != nil {
		t.Fatal(err)
	}
	_, err = Trash(d)
	_ = l.Unlock()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("Trash while locked: %v", err)
	}
	if _, err := os.Stat(d); err != nil {
		t.Fatal("a busy session was moved")
	}
}

func TestForkCopiesImagesAndRewindsTheJournal(t *testing.T) {
	isolate(t)
	cwd := t.TempDir()
	d, err := Create(cwd, CreateOptions{Interactive: false})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d, "images", "nested", "a.png"), "png-bytes")
	journal(t, d,
		`{"kind":"user","text":"one"}`,
		`{"kind":"user","text":"two"}`,
	)
	write(t, home.Session(d).Meta(), `{"turn":4,"status":"running","finish_summary":"x"}`)
	f, err := Fork(d, nil, []byte(`[{"items":0,"commit":null,"text":"one","time":1}]`), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer Remove(f)
	if b, err := os.ReadFile(filepath.Join(f, "images", "nested", "a.png")); err != nil || string(b) != "png-bytes" {
		t.Fatalf("image not copied: %q %v", b, err)
	}
	msgs := UserMessages(f)
	if len(msgs) != 1 || msgs[0].Text != "one" {
		t.Fatalf("messages after the rewind: %+v", msgs)
	}
	if len(UserMessages(d)) != 2 {
		t.Fatal("the source journal changed")
	}
	in, ok := ReadInfo(f)
	if !ok || in.Title != "Untitled (branch)" || in.Interactive {
		t.Fatalf("fork info %+v", in)
	}
	if got := Messages(f); len(got) != 1 || got[0].Text != "one" {
		t.Fatalf("messages.json of the fork: %+v", got)
	}
	meta, _ := os.ReadFile(home.Session(f).Meta())
	if gjson.GetBytes(meta, "status").String() != "idle" || gjson.GetBytes(meta, "finish_summary").Type != gjson.Null {
		t.Fatalf("fork meta: %s", meta)
	}
	if err := SetTitle(f, "Named (branch)"); err != nil {
		t.Fatal(err)
	}
	ff, err := Fork(f, nil, nil, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer Remove(ff)
	if in, _ := ReadInfo(ff); in.Title != "Named (branch)" {
		t.Fatalf("a fork of a branch is titled %q", in.Title)
	}
}
