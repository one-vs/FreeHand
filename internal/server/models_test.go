package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
)

func TestModelIconsAreNamedInABatchAndServedAsSandboxedSVG(t *testing.T) {
	tmp := tmpHome(t)
	c := newClient(t, filepath.Join(tmp, "w"))
	st, out := c.request("/api/model-icons", map[string]any{"models": []any{"claude-opus-4-5", "gpt-5", "mystery-7b", ""}})
	icons, _ := out["icons"].(map[string]any)
	if st != 200 || icons["claude-opus-4-5"] != "claude-color" || icons["mystery-7b"] != "" || len(icons) != 3 {
		t.Fatalf("icons: %d %v", st, out)
	}
	req, _ := http.NewRequest(http.MethodGet, c.base+"/api/model-icons/claude-color.svg", nil)
	req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/svg+xml" ||
		!strings.HasPrefix(resp.Header.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(string(body), "<svg") {
		t.Fatalf("svg: %d %v", resp.StatusCode, resp.Header)
	}
	if st, out := c.request("/api/model-icons/nope-nope.svg", nil); st != 404 || out["error"] != "No such icon." {
		t.Fatalf("missing icon: %d %v", st, out)
	}
}

// fakeModels is a service whose /models answers with status (200: two models).
func fakeModels(t *testing.T, status *atomic.Int32) *httptest.Server {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		if s := int(status.Load()); s != 200 {
			w.WriteHeader(s)
			_, _ = w.Write([]byte(`{"error":"secret sk-123 text"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2"}]}`))
	}))
	t.Cleanup(h.Close)
	return h
}

func TestModelsAreListedFromTheServiceAndItsFailureIsOnlyACategory(t *testing.T) {
	tmp := tmpHome(t)
	var status atomic.Int32
	status.Store(200)
	fake := fakeModels(t, &status)
	d := config.NewDoc()
	_ = d.Set("provider", config.ProviderChat)
	_ = d.Set("api_base", fake.URL+"/v1")
	_ = d.Set("auth", "none")
	_ = d.Set("model", "m1")
	if err := config.WriteSettings(d); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, filepath.Join(tmp, "w"))
	st, out := c.request("/api/models", nil)
	models, _ := out["models"].([]any)
	if st != 200 || len(models) != 2 || models[0] != "m1" || out["current"] != "m1" || out["models_scope"] == "" {
		t.Fatalf("models: %d %v", st, out)
	}
	if _, ok := out["efforts"].(map[string]any)["m2"]; !ok {
		t.Fatalf("efforts: %v", out)
	}
	// the list fetched is shown at once from now on; a list not fetched before is asked for
	status.Store(401)
	if st, out = c.request("/api/models", nil); st != 200 || len(out["models"].([]any)) != 2 {
		t.Fatalf("kept list: %d %v", st, out)
	}
	modelsMu.Lock()
	clear(modelsSeen)
	modelsMu.Unlock()
	st, out = c.request("/api/models", nil)
	if st != 502 || out["code"] != "discovery_unauthorized" || strings.Contains(out["error"].(string), "sk-123") {
		t.Fatalf("401: %d %v", st, out)
	}
}

func TestConnectionsAreSavedGivenModelsActivatedAndDeleted(t *testing.T) {
	tmp := tmpHome(t)
	var status atomic.Int32
	status.Store(200)
	fake := fakeModels(t, &status)
	c := newClient(t, filepath.Join(tmp, "w"))
	st, ov := c.request("/api/workbench/connections", nil)
	if st != 200 || ov["active"] != "current" || len(ov["items"].([]any)) != 1 || len(ov["presets"].([]any)) < 10 {
		t.Fatalf("overview: %d %v", st, ov)
	}
	cfg := map[string]any{"provider": config.ProviderChat, "api_base": fake.URL + "/v1/", "auth": "none"}
	st, saved := c.request("/api/workbench/connection", map[string]any{"name": " Local ", "config": cfg})
	cid, _ := saved["id"].(string)
	if st != 200 || cid == "" || saved["check_required"] != true {
		t.Fatalf("save: %d %v", st, saved)
	}
	if st, out := c.request("/api/workbench/connection", map[string]any{"name": "x", "config": map[string]any{"bogus": 1}}); st != 400 || out["error"] != "Unknown connection setting." {
		t.Fatalf("bad config: %d %v", st, out)
	}
	st, listed := c.request("/api/workbench/connection-models", map[string]any{"id": cid})
	if st != 200 || len(listed["models"].([]any)) != 2 {
		t.Fatalf("connection-models: %d %v", st, listed)
	}
	if st, out := c.request("/api/workbench/connection", map[string]any{"operation": "models", "id": cid,
		"models": []any{"a", "a", " b ", ""}}); st != 200 || out["ok"] != true {
		t.Fatalf("models: %d %v", st, out)
	}
	st, picked := c.request("/api/models?connection="+cid, nil)
	if m, _ := picked["models"].([]any); st != 200 || len(m) != 2 || m[0] != "a" || m[1] != "b" {
		t.Fatalf("saved list: %d %v", st, picked)
	}
	if st, out := c.request("/api/workbench/connection", map[string]any{"operation": "activate", "id": cid}); st != 400 ||
		!strings.Contains(out["error"].(string), "default model") {
		t.Fatalf("activate without model: %d %v", st, out)
	}
	if st, out := c.request("/api/workbench/connection", map[string]any{"operation": "activate", "id": cid,
		"model": "a"}); st != 200 {
		t.Fatalf("activate: %d %v", st, out)
	}
	if st, _ := c.request("/api/workbench/connection", map[string]any{"operation": "delete", "id": cid,
		"confirm": true}); st != 409 {
		t.Fatalf("delete active: %d", st)
	}
	if st, out := c.request("/api/workbench/connection", map[string]any{"operation": "delete", "id": "current",
		"confirm": true}); st != 200 {
		t.Fatalf("delete other: %d %v", st, out)
	}
	_, ov = c.request("/api/workbench/connections", nil)
	if ov["active"] != cid || len(ov["items"].([]any)) != 1 {
		t.Fatalf("after: %v", ov)
	}
}
