package server

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
)

// A gateway's model list takes seconds to fetch, and a picker that waits for it
// feels broken: what was fetched is kept for the process (per service, not per
// key value) and shown at once, and fetched again behind it when old.
const modelsFresh = 600 * time.Second

type seenModels struct {
	at   time.Time
	list []string
}

var (
	modelsMu      sync.Mutex
	modelsSeen    = map[string]seenModels{}
	modelsWarming = map[string]bool{}
	// fetchModelsFn asks the service; tests stand in for it.
	fetchModelsFn = fetchModels
)

// modelsKey names the service a list was fetched from.
func modelsKey(cfg *config.Doc) string {
	var key []string
	if gw := cfg.Get("gateway"); gw.IsObject() && len(gw.Map()) > 0 {
		var v any
		_ = json.Unmarshal([]byte(gw.Raw), &v)
		key = []string{"gateway", gw.Get("api_base").String(), gw.Get("api_key_env").String(), sortedJSON(v)}
	} else {
		provider := docStr(cfg, "provider")
		if provider == "" {
			provider = config.ProviderResponses
		}
		authMode := docStr(cfg, "auth")
		if authMode == "" {
			authMode = "auto"
		}
		key = []string{provider, docStr(cfg, "api_base"), docStr(cfg, "api_key_env"), authMode}
	}
	raw, _ := json.Marshal(key)
	return string(raw)
}

// sortedJSON is v as JSON with object keys in order.
func sortedJSON(v any) string {
	raw, _ := json.Marshal(v) // encoding/json writes map keys sorted
	return string(raw)
}

// listModels fetches the list now and keeps it.
func listModels(cfg *config.Doc) ([]string, error) {
	got, err := fetchModelsFn(cfg)
	if err != nil {
		return nil, err
	}
	modelsMu.Lock()
	modelsSeen[modelsKey(cfg)] = seenModels{time.Now(), append([]string(nil), got...)}
	modelsMu.Unlock()
	return got, nil
}

// modelsNow is the list at once when it was fetched before (fetched again in the
// background when old), else fetched now.
func modelsNow(cfg *config.Doc) ([]string, error) {
	key := modelsKey(cfg)
	modelsMu.Lock()
	hit, ok := modelsSeen[key]
	modelsMu.Unlock()
	if !ok {
		return listModels(cfg)
	}
	warmModels(cfg, key)
	return append([]string(nil), hit.list...), nil
}

// warmModels fetches the list in the background unless it is fresh or on its way.
func warmModels(cfg *config.Doc, key string) {
	modelsMu.Lock()
	hit, ok := modelsSeen[key]
	if modelsWarming[key] || (ok && time.Since(hit.at) < modelsFresh) {
		modelsMu.Unlock()
		return
	}
	modelsWarming[key] = true
	modelsMu.Unlock()
	cfg = cfg.Clone()
	go func() {
		defer func() {
			modelsMu.Lock()
			delete(modelsWarming, key)
			modelsMu.Unlock()
		}()
		_, _ = listModels(cfg) // no key, no network: the picker says so when it is opened
	}()
}
