package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/modelmeta"
	"github.com/tidwall/gjson"
)

// DefaultCatalogURL is the model catalog `freehand models --sync` reads.
const DefaultCatalogURL = "https://models.dev/api.json"

// ModelsTTL is how long a model listing in models.json is fresh.
const ModelsTTL = 24 * time.Hour

// ContextWindows are known context windows used when neither models.json nor the
// bundled catalog has one.
var ContextWindows = map[string]int64{
	"gpt-6.2-astra": 1050000, "gpt-6.2-sol": 1050000, "gpt-6.1-terra": 1050000,
	"gpt-6.1-sol": 500000, "gpt-6-astra": 272000, "gpt-6-sol": 272000, "gpt-6-luna": 272000,
	"gpt-5.6-sol": 272000, "gpt-5.6-terra": 272000, "gpt-5.6-luna": 272000,
	"claude-fable-5-2": 1000000, "claude-fable-5-1": 1000000, "claude-fable-5": 1000000,
	"claude-opus-5-5": 1000000,
	"claude-opus-5":   1000000, "claude-opus-4-8": 1000000, "claude-opus-4-7": 1000000,
	"claude-opus-4-6": 1000000, "claude-sonnet-4-6": 1000000, "claude-sonnet-5-5": 1000000,
	"claude-sonnet-5": 1000000, "claude-haiku-5-5": 1000000, "claude-haiku-4-5": 200000,
	"claude-sonnet-4-5": 200000, "claude-opus-4-5": 200000,
	"gemini-4-neon": 1048576, "gemini-4-hydrogen": 1048576, "gemini-4-carbon": 1048576,
	"gemini-4-argon": 1048576, "gemini-3.8-flash": 1048576, "gemini-3.1-pro-preview": 1048576,
	"gemini-2.5-pro": 1048576, "gemini-2.5-flash": 1048576,
	"deepseek-v4-pro": 1048576, "deepseek-v4.1-flash": 1048576, "deepseek-v4-flash": 1048576,
	"deepseek-chat": 128000, "deepseek-reasoner": 128000,
	"kimi-k3.1-pro": 1048576, "kimi-k3": 1048576, "kimi-k2.7-code": 262144, "kimi-k2.6": 262144,
	"qwen4-max": 1000000, "qwen3.8-max": 1000000, "qwen3.8-flash": 1000000,
	"glm-5.3": 1048576, "glm-5.3-flash": 1048576, "glm-5": 200000, "glm-4.7": 200000,
	"MiniMax-M3": 1000000, "MiniMax-M3.1-Flash": 1048576, "minimax-m3": 1000000,
	"minimax-m3.1-flash": 1048576, "mistral-large-4": 1048576, "mistral-large-4-0": 1048576,
	"devstral-2512": 262144, "gpt-oss-120b": 131072,
	"grok-4.7": 500000, "grok-4.6": 500000, "grok-4.5": 500000, "grok-4": 256000,
}

// readModelsFile reads models.json; tests put a reader that fails in its place.
var readModelsFile = home.ReadFile

// ModelsCache is models.json: {"fetched", "models": {slug: {...}}, "efforts"}.
func ModelsCache() gjson.Result {
	raw, err := readModelsFile(home.ModelsPath())
	if err != nil {
		return gjson.Parse("{}")
	}
	r := gjson.ParseBytes(raw)
	if !r.IsObject() {
		return gjson.Parse("{}")
	}
	return r
}

// modelsForUpdate is models.json for a writer of it: {} when the file is
// missing or holds no object, an error when it is there but cannot be read, so
// that the writer leaves it as it is instead of replacing it with what it lacks.
func modelsForUpdate() (gjson.Result, error) {
	raw, err := readModelsFile(home.ModelsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return gjson.Parse("{}"), nil
	}
	if err != nil {
		return gjson.Result{}, err
	}
	if r := gjson.ParseBytes(raw); r.IsObject() {
		return r, nil
	}
	return gjson.Parse("{}"), nil
}

// ModelsStale reports whether the model listing is older than ModelsTTL.
func ModelsStale() bool {
	f := ModelsCache().Get("fetched").Float()
	return float64(time.Now().Unix())-f > ModelsTTL.Seconds()
}

// ContextWindow is the context window of model (0 when unknown): from known
// (models.json's models when not given), the built-in table, then the bundled catalog.
func ContextWindow(model string, known *gjson.Result) int64 {
	var k gjson.Result
	if known == nil {
		k = ModelsCache().Get("models")
	} else {
		k = *known
	}
	if n := modelmeta.Clean(k.Get(gjson.Escape(model))).ContextWindow; n != 0 {
		return n
	}
	bm := agent.BaseModel(model)
	for _, name := range []string{model, bm, strings.ToLower(bm)} {
		if n := ContextWindows[name]; n != 0 {
			return n
		}
	}
	if n := modelmeta.Lookup(model).ContextWindow; n != 0 {
		return n
	}
	return modelmeta.Lookup(bm).ContextWindow
}

// ModelMetadata is everything known of model.
func ModelMetadata(model string) modelmeta.Meta {
	known := ModelsCache().Get("models")
	m := modelmeta.Lookup(model)
	if m.ContextWindow == 0 && m.MaxOutputTokens == 0 && m.InputModalities == nil && m.Reasoning == nil {
		m = modelmeta.Lookup(agent.BaseModel(model))
	}
	m = m.Merge(modelmeta.Clean(known.Get(gjson.Escape(model))))
	if w := ContextWindow(model, &known); w != 0 {
		m.ContextWindow = w
	}
	return m
}

// ModelEfforts is the reasoning efforts to offer for model (default: the config's)
// at the config's service: those the service publishes, none when it cannot be
// set, and every level but "none" when nothing is known.
func ModelEfforts(cfg *config.Doc, model string) []string {
	name := model
	if name == "" {
		name = str(cfg.Get("model"))
	}
	cached := modelmeta.CleanEfforts(ModelsCache().Get("efforts"))
	found := modelmeta.Efforts([]map[string]map[string]string{cached, modelmeta.BundledEfforts()},
		cfg.Get("api_base").String(), name)
	if found == nil {
		return append([]string(nil), modelmeta.DefaultEfforts...)
	}
	return found
}

func fitAny(effort any, offered []string) any {
	return modelmeta.FitEffort(effort, offered, DefaultEffort)
}

func anyOf(r gjson.Result) any {
	switch r.Type {
	case gjson.String:
		return r.Str
	case gjson.Null:
		return nil
	}
	if !r.Exists() {
		return nil
	}
	return json.RawMessage(r.Raw)
}

func sameAny(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// ModelChanges is what switching cfg to model changes: the per-model options
// configured for it over the connection's defaults, its context window, and an
// effort it takes.
func ModelChanges(cfg *config.Doc, model string) *config.Doc {
	changed := config.NewDoc()
	options := cfg.Get("model_options")
	defaults := cfg.Get("model_defaults")
	if !truthy(options) {
		w := defaults.Get("context_window")
		if truthy(w) {
			_ = changed.SetRaw("context_window", []byte(w.Raw))
		} else {
			setWindow(changed, "context_window", ContextWindow(model, nil))
		}
	} else {
		for _, k := range []string{"context_window", "max_output_tokens", "request_extra", "service_tier"} {
			_ = changed.SetRaw(k, rawOrNull(defaults.Get(k)))
		}
		if e := defaults.Get("reasoning_effort"); e.Exists() {
			_ = changed.SetRaw("reasoning_effort", []byte(e.Raw))
		} else {
			_ = changed.Set("reasoning_effort", DefaultEffort)
		}
		options.Get(gjson.Escape(model)).ForEach(func(k, v gjson.Result) bool {
			if v.Type != gjson.Null {
				_ = changed.SetRaw(k.String(), []byte(v.Raw))
			}
			return true
		})
		if !truthy(changed.Get("context_window")) {
			setWindow(changed, "context_window", ContextWindow(model, nil))
		}
	}
	effortR := changed.Get("reasoning_effort")
	if !effortR.Exists() {
		effortR = cfg.Get("reasoning_effort")
	}
	effort := anyOf(effortR)
	merged := cfg.Clone()
	_ = merged.Update(changed)
	fitted := fitAny(effort, ModelEfforts(merged, model))
	if !sameAny(fitted, effort) {
		_ = changed.Set("reasoning_effort", fitted)
	}
	return changed
}

// ---- model listings ----------------------------------------------------------------------------------------- //

var httpClient = &http.Client{Timeout: 60 * time.Second}

func getJSON(ctx context.Context, url string, header map[string]string) (gjson.Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return gjson.Result{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "freehand/"+agent.Version)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return gjson.Result{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return gjson.Result{}, err
	}
	if resp.StatusCode >= 400 {
		return gjson.Result{}, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	if !gjson.ValidBytes(body) {
		return gjson.Result{}, fmt.Errorf("%s did not answer with JSON", url)
	}
	return gjson.ParseBytes(body), nil
}

// ListedModel is one model of a service's listing.
type ListedModel struct {
	Slug, DisplayName string
	ContextWindow     int64
}

// RefreshModels fetches a service's model list with its context windows and
// merges it into models.json (entries of other services are kept).
func RefreshModels(ctx context.Context, token, apiBase, provider string) ([]ListedModel, error) {
	var models []ListedModel
	base := strings.TrimRight(apiBase, "/")
	if provider == config.ProviderAnthropic {
		data, err := getJSON(ctx, base+"/v1/models?limit=1000", map[string]string{
			"X-Api-Key": token, "anthropic-version": "2023-06-01"})
		if err != nil {
			return nil, err
		}
		for _, m := range data.Get("data").Array() {
			models = append(models, ListedModel{m.Get("id").String(), m.Get("display_name").String(),
				m.Get("max_input_tokens").Int()})
		}
	} else {
		h := map[string]string{}
		if token != "" {
			h["Authorization"] = "Bearer " + token
		}
		data, err := getJSON(ctx, base+"/models", h)
		if err != nil {
			return nil, err
		}
		if ms := data.Get("models"); ms.IsArray() && len(ms.Array()) > 0 {
			for _, m := range ms.Array() {
				models = append(models, ListedModel{m.Get("slug").String(), m.Get("display_name").String(),
					m.Get("context_window").Int()})
			}
		} else {
			for _, m := range data.Get("data").Array() {
				if !m.IsObject() {
					continue
				}
				name := m.Get("name").String()
				if name == "" {
					name = m.Get("display_name").String()
				}
				var w int64
				for _, k := range []string{"context_window", "context_length", "max_model_len", "input_token_limit",
					"top_provider.context_length"} {
					if w = m.Get(k).Int(); w != 0 {
						break
					}
				}
				models = append(models, ListedModel{m.Get("id").String(), name, w})
			}
		}
	}
	err := home.WithLock(home.ConfigLockPath(), func() error {
		prev, err := modelsForUpdate()
		if err != nil {
			return err
		}
		known := config.NewDoc()
		if k := prev.Get("models"); k.IsObject() {
			known, _ = config.ParseDoc([]byte(k.Raw))
		}
		for _, m := range models {
			if m.Slug == "" {
				continue
			}
			entry := config.NewDoc()
			if p := known.Get(m.Slug); p.IsObject() {
				entry, _ = config.ParseDoc([]byte(p.Raw))
			}
			if m.DisplayName != "" {
				_ = entry.Set("display_name", m.DisplayName)
			}
			if m.ContextWindow != 0 {
				_ = entry.Set("context_window", m.ContextWindow)
			}
			if provider == config.ProviderAnthropic {
				_ = entry.Set("visibility", "list")
			}
			_ = known.SetRaw(m.Slug, entry.Bytes())
		}
		out := config.NewDoc()
		_ = out.SetRaw("fetched", []byte(PyFloat(Now())))
		_ = out.SetRaw("models", known.Bytes())
		if e := prev.Get("efforts"); truthy(e) {
			_ = out.SetRaw("efforts", []byte(e.Raw))
		}
		return WriteJSON(home.ModelsPath(), out.Bytes())
	})
	return models, err
}

// SyncCatalog merges context windows, limits, capabilities, prices and effort
// levels from a model catalog into models.json and returns the number of entries
// updated; 0 when the catalog URL is empty.
func SyncCatalog(ctx context.Context, url string) (int, error) {
	if url == "" {
		s := config.LoadSettings()
		if v := s.Get("model_catalog_url"); v.Exists() {
			url = str(v)
		} else {
			url = DefaultCatalogURL
		}
	}
	if url == "" {
		return 0, nil
	}
	raw, err := getJSON(ctx, url, nil)
	if err != nil {
		return 0, err
	}
	if !raw.IsObject() {
		return 0, nil
	}
	updates := modelmeta.Build(raw)
	efforts := modelmeta.BuildEfforts(raw)
	raw.ForEach(func(_, prov gjson.Result) bool {
		prov.Get("models").ForEach(func(slug, info gjson.Result) bool {
			if !info.IsObject() {
				return true
			}
			entry := map[string]any{}
			if n := info.Get("name"); truthy(n) {
				entry["display_name"] = n.String()
			}
			cost := info.Get("cost")
			if cost.IsObject() && cost.Get("input").Type == gjson.Number && cost.Get("output").Type == gjson.Number {
				in := cost.Get("input").Float() / 1e6
				cw := in
				if v := cost.Get("cache_write"); v.Type == gjson.Number {
					cw = v.Float() / 1e6
				}
				entry["pricing"] = map[string]float64{"input": in, "cached_input": cost.Get("cache_read").Float() / 1e6,
					"cache_write": cw, "output": cost.Get("output").Float() / 1e6}
			}
			if len(entry) == 0 {
				return true
			}
			s := slug.String()
			bare := s
			if i := strings.LastIndex(s, "/"); i >= 0 {
				bare = s[i+1:]
			}
			for _, key := range []string{s, bare} {
				u := updates[key]
				if u == nil {
					u = map[string]any{}
					updates[key] = u
				}
				for k, v := range entry {
					u[k] = v
				}
			}
			return true
		})
		return true
	})
	if len(updates) == 0 {
		return 0, nil
	}
	err = home.WithLock(home.ConfigLockPath(), func() error {
		cache, err := modelsForUpdate()
		if err != nil {
			return err
		}
		known := config.NewDoc()
		if k := cache.Get("models"); k.IsObject() {
			known, _ = config.ParseDoc([]byte(k.Raw))
		}
		keys := make([]string, 0, len(updates))
		for k := range updates {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, slug := range keys {
			entry := config.NewDoc()
			if p := known.Get(slug); p.IsObject() {
				entry, _ = config.ParseDoc([]byte(p.Raw))
			}
			for k, v := range updates[slug] {
				_ = entry.Set(k, v)
			}
			_ = known.SetRaw(slug, entry.Bytes())
		}
		out := config.NewDoc()
		now := PyFloat(Now())
		_ = out.SetRaw("fetched", []byte(now))
		_ = out.SetRaw("catalog_synced", []byte(now))
		_ = out.SetRaw("models", known.Bytes())
		if len(efforts) > 0 {
			_ = out.Set("efforts", efforts)
		} else if e := cache.Get("efforts"); truthy(e) {
			_ = out.SetRaw("efforts", []byte(e.Raw))
		} else {
			_ = out.SetRaw("efforts", []byte("{}"))
		}
		return WriteJSON(home.ModelsPath(), out.Bytes())
	})
	return len(updates), err
}
