package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/workbench"
	"github.com/tidwall/gjson"
)

// guidance is the program's own advice on model discovery, safe to show as it is.
type guidance string

func (g guidance) Error() string { return string(g) }

var httpStatusRE = regexp.MustCompile(`HTTP (\d{3})`)

// discoveryError maps a failed model listing to a category and a message of the
// program's own: a service's text can carry credentials and never leaves.
func discoveryError(err error) (string, string) {
	var g guidance
	if errors.As(err, &g) {
		return "credentials", string(g)
	}
	if m := httpStatusRE.FindStringSubmatch(err.Error()); m != nil {
		status, _ := strconv.Atoi(m[1])
		switch status {
		case 401:
			return "unauthorized", "Authentication failed (HTTP 401). Check the API key or sign in again."
		case 403:
			return "forbidden", "Access denied (HTTP 403). Check this credential's permissions."
		case 404, 405:
			return "unsupported", "Model list endpoint not found or unsupported (HTTP " + m[1] + "). " +
				"Check the address; a model ID can still be entered manually."
		case 408, 504:
			return "timeout", "Connection check timed out. Try again later."
		}
		return "http", "The service could not list models (HTTP " + m[1] + "). Try again later."
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "timeout", "Connection check timed out. Try again later."
	}
	if errors.Is(err, auth.ErrNeedLogin) {
		return "credentials", "Credentials are unavailable. Check the key variable or sign in again."
	}
	var ue *url.Error
	var oe *net.OpError
	if errors.As(err, &ue) || errors.As(err, &oe) || errors.As(err, &ne) {
		return "network", "Could not reach the service. Check the address, network and TLS certificates."
	}
	return "unknown", "Could not load models. This service may not support model discovery; " +
		"a model ID can still be entered manually."
}

func discoveryFail(err error) *APIError {
	code, msg := discoveryError(err)
	return &APIError{Status: http.StatusBadGateway, Msg: msg, Code: "discovery_" + code}
}

func docStr(d *config.Doc, key string) string {
	v := d.Get(key)
	if !v.Exists() || v.Type == gjson.Null {
		return ""
	}
	if v.Type == gjson.String {
		return v.Str
	}
	return v.Raw
}

// fetchModels lists the models a session with cfg can switch to, asking the service now.
func fetchModels(cfg *config.Doc) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	provider := docStr(cfg, "provider")
	if provider == "" {
		provider = config.ProviderResponses
	}
	store := auth.NewStore()
	slugs := func(ms []auth.Model, err error) ([]string, error) {
		if err != nil {
			return nil, err
		}
		out := []string{}
		for _, m := range ms {
			out = append(out, m.Slug)
		}
		return out, nil
	}
	if provider == config.ProviderCopilot {
		return nil, guidance("GitHub Copilot is not supported in this build of Freehand.")
	}
	if gw := cfg.Get("gateway"); gw.IsObject() && len(gw.Map()) > 0 {
		return slugs(store.ListModels(ctx, auth.APIKey(gw.Get("api_key_env").String()), gw.Get("api_base").String()))
	}
	if docStr(cfg, "auth") == "google" {
		if p := auth.GoogleProblem(); p != "" {
			return nil, guidance(p)
		}
		return nil, guidance("Vertex AI does not list its models here; enter a model ID, like google/gemini-4-neon " +
			"or claude-opus-5-5.")
	}
	base := docStr(cfg, "api_base")
	official := strings.TrimRight(base, "/") == strings.TrimRight(config.DefaultsOf(config.ProviderResponses).APIBase, "/")
	if provider == config.ProviderResponses && official && control.PlanSigns(cfg) {
		token, err := store.AccessToken(context.Background(), false)
		if err != nil {
			return nil, err
		}
		c5, cancel5 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel5()
		return slugs(store.ListModels(c5, token, base))
	}
	key := ""
	if docStr(cfg, "auth") != "none" {
		key = auth.APIKey(docStr(cfg, "api_key_env"))
	}
	if provider == config.ProviderAnthropic {
		if key == "" {
			return nil, guidance("No Anthropic API key: `freehand login anthropic` saves one (or set $" +
				docStr(cfg, "api_key_env") + ").")
		}
		c5, cancel5 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel5()
		listed, err := session.RefreshModels(c5, key, base, provider)
		if err != nil {
			return nil, err
		}
		out := []string{}
		for _, m := range listed {
			out = append(out, m.Slug)
		}
		return out, nil
	}
	if key != "" || provider == config.ProviderChat || docStr(cfg, "auth") == "none" {
		return slugs(store.ListModels(ctx, key, base))
	}
	return []string{}, nil
}

// savedModels is the model list saved for the connection cfg names, while that
// profile still describes the same service; nil means discover.
func savedModels(cfg *config.Doc) []string {
	settings := config.LoadSettings()
	cid := docStr(cfg, "connection_id")
	if cid == "" {
		return nil
	}
	profile := settings.GetPath(config.Path("connections", cid))
	models := profile.Get("models")
	if !models.IsArray() || len(models.Array()) == 0 {
		return nil
	}
	var out []string
	for _, m := range models.Array() {
		if m.Type != gjson.String || m.Str == "" {
			return nil
		}
		out = append(out, m.Str)
	}
	pc := profile.Get("config")
	if !pc.IsObject() {
		return nil
	}
	gw := cfg.Get("gateway")
	same := func(a, b gjson.Result) bool {
		an := !a.Exists() || a.Type == gjson.Null
		bn := !b.Exists() || b.Type == gjson.Null
		if an || bn {
			return an == bn
		}
		var x, y any
		_ = json.Unmarshal([]byte(a.Raw), &x)
		_ = json.Unmarshal([]byte(b.Raw), &y)
		xa, _ := json.Marshal(x)
		ya, _ := json.Marshal(y)
		return string(xa) == string(ya)
	}
	if !same(gw, pc.Get("gateway")) {
		return nil
	}
	if !truthyResult(gw) {
		other, err := config.ParseDoc([]byte(pc.Raw))
		if err != nil || config.IdentityOf(cfg) != config.IdentityOf(other) {
			return nil
		}
	}
	return out
}

func truthyResult(v gjson.Result) bool {
	switch {
	case !v.Exists() || v.Type == gjson.Null || v.Type == gjson.False:
		return false
	case v.Type == gjson.String:
		return v.Str != ""
	case v.Type == gjson.Number:
		return v.Num != 0
	case v.IsArray():
		return len(v.Array()) > 0
	case v.IsObject():
		return len(v.Map()) > 0
	}
	return true
}

// modelsFor is the picker's answer for cfg: the saved list or a discovery, the
// current model, the picker's identity and each model's reasoning efforts.
func modelsFor(cfg *config.Doc) (map[string]any, error) {
	models := savedModels(cfg)
	if models == nil {
		var err error
		if models, err = fetchModels(cfg); err != nil {
			return nil, discoveryFail(err)
		}
	}
	efforts := map[string]any{}
	for _, m := range models {
		e := session.ModelEfforts(cfg, m)
		if e == nil {
			e = []string{}
		}
		efforts[m] = e
	}
	return map[string]any{"models": models, "current": jsonValue(cfg.Get("model")),
		"models_scope": control.ModelsScope(cfg), "efforts": efforts}, nil
}

// modelsReply answers GET /api/models: what a session started here could use, or
// with ?connection= what a saved connection's picker shows.
func (s *Server) modelsReply(w http.ResponseWriter, query map[string]any) error {
	cwd, _, err := s.location(query)
	if err != nil {
		return err
	}
	if cwd == "" {
		cwd = s.Cwd
	}
	var cfg *config.Doc
	if cid, _ := query["connection"].(string); cid != "" {
		if cfg, err = pickerConfig(cid, cwd); err != nil {
			return err
		}
	} else if cfg, err = session.NewConfig(cwd, true, nil); err != nil {
		return err
	}
	out, err := modelsFor(cfg)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// pickerConfig is the config a new session would get were connection cid active,
// without the active connection's gateway and overrides leaking into it.
func pickerConfig(cid, cwd string) (*config.Doc, error) {
	settings, err := config.ReadSettings()
	if err != nil {
		return nil, err
	}
	data, err := config.Materialize(settings)
	if err != nil {
		return nil, connErr(err)
	}
	raw := data.GetPath(config.Path("connections", cid, "config"))
	if !raw.IsObject() {
		return nil, apiErr(http.StatusNotFound, "Connection not found.")
	}
	conn, _ := config.ParseDoc([]byte(raw.Raw))
	name := docStr(conn, "provider")
	if name == "" {
		name = config.ProviderResponses
	}
	over := config.NewDoc()
	_ = over.Set("provider", name)
	cfg, err := session.NewConfig(cwd, true, over)
	if err != nil {
		return nil, err
	}
	for _, k := range append(append([]string{}, config.ConnectionSettings...), "accounts", "model_defaults",
		"connection_id") {
		cfg.Delete(k)
	}
	prov := config.DefaultsOf(name)
	_ = cfg.Set("provider", name)
	if prov.APIBase != "" {
		_ = cfg.Set("api_base", prov.APIBase)
	} else {
		_ = cfg.Set("api_base", nil)
	}
	_ = cfg.Set("api_key_env", prov.APIKeyEnv)
	_ = cfg.Set("auth", "auto")
	_ = cfg.Set("gateway", nil)
	if err := cfg.Update(conn); err != nil {
		return nil, err
	}
	if !cfg.Get("model").Exists() {
		if m := session.DefaultModels[name]; m != "" {
			_ = cfg.Set("model", m)
		} else {
			_ = cfg.Set("model", nil)
		}
	}
	if gw := conn.Get("gateway"); truthyResult(gw) {
		model := docStr(conn, "model")
		if model == "" {
			model = session.DefaultModel
		}
		if err := cfg.Update(session.GatewayRoute(model, gw)); err != nil {
			return nil, err
		}
	}
	_ = cfg.Set("connection_id", cid)
	return cfg, nil
}

func connErr(err error) error {
	var ce *config.Error
	if errors.As(err, &ce) {
		return apiErr(ce.Status, ce.Msg)
	}
	return err
}

// connectionModels answers the workbench's connection-models: a saved connection's
// models fetched now, with what is known of each.
func (s *Server) connectionModels(data map[string]any) (any, error) {
	cid, _ := data["id"].(string)
	cfg, err := pickerConfig(cid, s.Cwd)
	if err != nil {
		return nil, benchErr(err)
	}
	names, err := fetchModels(cfg)
	if err != nil {
		code, msg := discoveryError(err)
		return nil, benchFailCode(http.StatusBadGateway, msg, "discovery_"+code)
	}
	meta := map[string]any{}
	for _, n := range names {
		meta[n] = session.ModelMetadata(n).Map()
	}
	return map[string]any{"models": names, "current": jsonValue(cfg.Get("model")), "metadata": meta}, nil
}

// credential says what signs a connection's requests and whether it is ready.
func credential(cfg *config.Doc) map[string]any {
	provider := docStr(cfg, "provider")
	if provider == "" {
		provider = config.ProviderResponses
	}
	if provider == config.ProviderCopilot {
		return map[string]any{"source": "", "variable": "COPILOT_GITHUB_TOKEN", "ready": false, "saved": false}
	}
	mode := docStr(cfg, "auth")
	if mode == "" {
		mode = "auto"
	}
	if mode == "google" {
		ready := auth.GoogleProblem() == ""
		src := ""
		if ready {
			src = "sign-in"
		}
		return map[string]any{"source": src, "variable": "", "ready": ready, "saved": false}
	}
	env := cfg.GetPath(config.Path("gateway", "api_key_env")).String()
	if env == "" {
		env = docStr(cfg, "api_key_env")
	}
	if env == "" {
		env = config.DefaultsOf(provider).APIKeyEnv
	}
	keys := auth.NewStore().APIKeys()
	source := ""
	switch {
	case mode == "none":
		source = "none"
	case control.PlanSigns(cfg):
		if auth.NewStore().HasLogin() {
			source = "sign-in"
		}
	case os.Getenv(env) != "":
		source = "environment"
	case keys[env] != "":
		source = "saved"
	}
	return map[string]any{"source": source, "variable": env, "ready": source != "", "saved": keys[env] != ""}
}

// servicePreset is a built-in service as the page offers it; an address with open
// places comes with them, their patterns and the template.
func servicePreset(sv config.Service) map[string]any {
	cfg := map[string]any{"provider": sv.Provider}
	if sv.APIKeyEnv != "" {
		cfg["api_key_env"] = sv.APIKeyEnv
	}
	if sv.APIBase != "" {
		cfg["api_base"] = sv.APIBase
	}
	if sv.Model != "" {
		cfg["model"] = sv.Model
	}
	if filled, err := config.ServiceSettings(sv.ID, nil, ""); err == nil {
		var m map[string]any
		_ = json.Unmarshal(filled.Bytes(), &m)
		for k, v := range m {
			cfg[k] = v
		}
	}
	cfg["auth"] = "api_key"
	if sv.Auth != "" {
		cfg["auth"] = sv.Auth
	}
	out := map[string]any{"id": sv.ID, "name": sv.Label, "config": cfg}
	if pv := config.ServicePlaces(sv.ID); len(pv) > 0 {
		places := map[string]any{}
		for _, p := range pv {
			pl := config.Places[p.Name]
			places[p.Name] = map[string]any{"value": p.Value, "pattern": pl.Pattern, "what": pl.What}
		}
		out["places"] = places
		out["address"] = sv.APIBase
	}
	if sv.Deployment {
		out["deployment"] = true
	}
	if sv.Auth == "google" {
		out["signin"] = auth.GoogleProblem()
	}
	return out
}

// connectionsOverview is the workbench's list of saved connections and presets.
func connectionsOverview() (any, error) {
	settings, err := config.ReadSettings()
	if err != nil {
		return nil, benchFail(http.StatusBadRequest, err.Error())
	}
	data, err := config.Materialize(settings)
	if err != nil {
		return nil, benchErr(err)
	}
	items := []any{}
	data.Get("connections").ForEach(func(k, p gjson.Result) bool {
		cfg, _ := config.ParseDoc([]byte(p.Get("config").Raw))
		provider := docStr(cfg, "provider")
		if provider == "" {
			provider = config.ProviderResponses
		}
		var def any
		if m := session.DefaultModels[provider]; m != "" {
			def = m
		}
		var models any
		if p.Get("models").IsArray() {
			models = jsonValue(p.Get("models"))
		}
		items = append(items, map[string]any{"id": k.String(), "name": p.Get("name").String(),
			"config": jsonValue(p.Get("config")), "credential": credential(cfg), "default_model": def,
			"models": models})
		return true
	})
	presets := []any{
		map[string]any{"id": "custom", "name": "Custom compatible service",
			"config": map[string]any{"provider": config.ProviderChat, "auth": "api_key"}},
		map[string]any{"id": "copilot", "name": "GitHub Copilot",
			"config": map[string]any{"provider": config.ProviderCopilot, "auth": "auto"}},
		map[string]any{"id": "chatgpt", "name": "ChatGPT sign-in",
			"config": map[string]any{"provider": config.ProviderResponses, "auth": "chatgpt"}},
		map[string]any{"id": "ollama", "name": "Ollama (local)", "config": map[string]any{
			"provider": config.ProviderChat, "api_base": "http://localhost:11434/v1", "auth": "none"}},
		map[string]any{"id": "lmstudio", "name": "LM Studio (local)", "config": map[string]any{
			"provider": config.ProviderChat, "api_base": "http://localhost:1234/v1", "auth": "none"}},
	}
	for _, sv := range config.Services {
		presets = append(presets, servicePreset(sv))
	}
	return map[string]any{"active": data.String("active_connection"), "items": items, "presets": presets}, nil
}

var vertexRE = regexp.MustCompile(`^https?://[^/]+/v1/projects/[^/]+/locations/[^/]+/?$`)

// validateConnection checks a connection config and returns it without nulls,
// with its provider set and its address normalised.
func validateConnection(raw any) map[string]any {
	cfg, ok := raw.(map[string]any)
	allowed := map[string]bool{}
	for _, k := range config.ConnectionSettings {
		allowed[k] = true
	}
	if ok {
		for k := range cfg {
			ok = ok && allowed[k]
		}
	}
	need(ok, "Unknown connection setting.")
	b, _ := json.Marshal(cfg)
	need(len(b) <= 100_000, "Connection is too large.")
	validateAdvanced(cfg)
	out := map[string]any{}
	for k, v := range cfg {
		if v != nil {
			out[k] = v
		}
	}
	if _, ok := out["provider"]; !ok {
		out["provider"] = config.ProviderResponses
	}
	provider := pyStr(out["provider"])
	need(out["auth"] != "none" || provider != config.ProviderAnthropic,
		"Anthropic Messages currently requires an API key; use an API-key connection.")
	base := func(def string) string {
		if b, _ := out["api_base"].(string); b != "" {
			return strings.TrimRight(b, "/")
		}
		return strings.TrimRight(def, "/")
	}
	if provider == config.ProviderCopilot {
		cb := strings.TrimRight(config.DefaultsOf(config.ProviderCopilot).APIBase, "/")
		need((out["auth"] == nil || out["auth"] == "auto") && !truthy(out["gateway"]) &&
			!truthy(out["request_extra"]) && !truthy(out["max_output_tokens"]) && base(cb) == cb,
			"Copilot uses the official SDK sign-in, not a custom API.")
	}
	if out["auth"] == "google" {
		need((provider == config.ProviderChat || provider == config.ProviderAnthropic) && !truthy(out["gateway"]),
			"The Google Cloud sign-in is for Vertex AI's Chat Completions or Claude.")
		need(provider != config.ProviderAnthropic || vertexRE.MatchString(pyStr(out["api_base"])),
			"Claude on Vertex AI is reached at https://aiplatform.googleapis.com/v1/projects/<project>/locations/"+
				"<location>.")
	}
	if out["auth"] == "chatgpt" {
		need(provider == config.ProviderResponses && !truthy(out["gateway"]) &&
			base("https://api.openai.com/v1") == "https://api.openai.com/v1",
			"ChatGPT sign-in requires the official OpenAI Responses endpoint.")
	}
	if truthy(out["api_base"]) {
		need(!strings.Contains(pyStr(out["api_base"]), "{"),
			"Fill in the region, resource or project in the service's address.")
		checkEndpoint(out["api_base"])
		out["api_base"] = strings.TrimRight(out["api_base"].(string), "/")
	}
	return out
}

// cleanModels is the model list a connection saves: nonempty single-line IDs,
// de-duplicated in order, within the bounds of the rest of a connection.
func cleanModels(raw any) []string {
	list, ok := raw.([]any)
	need(ok, "models is a list of model IDs.")
	clean := []string{}
	seen := map[string]bool{}
	for _, v := range list {
		name, ok := v.(string)
		need(ok, "models is a list of model IDs.")
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		n := len([]rune(name))
		need(n <= 1000, "Each model ID is 1-1000 characters (got "+strconv.Itoa(n)+").")
		need(!strings.ContainsFunc(name, func(r rune) bool { return r < 32 || r == 127 }),
			"Each model ID must be a single line without control characters.")
		if !seen[name] {
			seen[name] = true
			clean = append(clean, name)
		}
	}
	need(len(clean) <= 1000, "models is a list of up to 1000 model IDs (got "+strconv.Itoa(len(clean))+").")
	b, _ := json.Marshal(clean)
	need(len(b) <= 100_000, "models is a list whose JSON is up to 100000 characters (got "+strconv.Itoa(len(b))+").")
	return clean
}

var connIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// mutateConnection saves, activates, deletes or sets the model list of a connection.
func mutateConnection(req map[string]any) (any, error) {
	operation := "save"
	if v, ok := req["operation"]; ok {
		operation, _ = v.(string)
	}
	need(operation == "save" || operation == "activate" || operation == "delete" || operation == "models",
		"Unknown connection operation.")
	for _, flag := range []string{"default", "remove_key", "confirm"} {
		if v, ok := req[flag]; ok {
			_, isBool := v.(bool)
			need(isBool, flag+" must be true or false.")
		}
	}
	var cid string
	if v, ok := req["id"]; ok && v != nil {
		s, isStr := v.(string)
		need(isStr && connIDRE.MatchString(s), "Invalid connection ID.")
		cid = s
	}
	var cfg map[string]any
	var name, key string
	removeKey := req["remove_key"] == true
	if operation == "save" {
		cfg = validateConnection(req["config"])
		n, ok := req["name"].(string)
		need(ok && len([]rune(strings.TrimSpace(n))) > 0 && len([]rune(n)) <= 80,
			"Name the connection (1–80 characters).")
		name = strings.TrimSpace(n)
		if v, ok := req["key"]; ok && v != nil {
			k, isStr := v.(string)
			need(isStr && len(strings.TrimSpace(k)) > 0 && len([]rune(k)) <= 20000, "Invalid API key.")
			key = k
		}
		need(!(key != "" || removeKey) || cfg["provider"] != config.ProviderCopilot,
			"Use GitHub Copilot sign-in instead of saving an API key.")
		need(!(key != "" && removeKey), "Choose either replacing or removing the key.")
	}
	var models []string
	if operation == "models" {
		models = cleanModels(req["models"])
		need(cid != "", "Choose a connection.")
	}
	checkRequired := false
	err := home.WithLock(home.ConfigLockPath(), func() error {
		settings, err := config.ReadSettings()
		if err != nil {
			return err
		}
		data, err := config.Materialize(settings)
		if err != nil {
			return err
		}
		active := data.String("active_connection")
		profile := func(id string) gjson.Result { return data.GetPath(config.Path("connections", id)) }
		if cid != "" {
			need(profile(cid).Exists(), "Connection not found.", http.StatusNotFound)
		}
		switch operation {
		case "save":
			provider := pyStr(cfg["provider"])
			if cid == active || req["default"] == true {
				need(truthy(cfg["model"]) || session.DefaultModels[provider] != "",
					"Choose a default model before using this connection for new conversations.")
			}
			need(cid != "" || len(data.Get("connections").Map()) < 100, "At most 100 connections may be saved.")
			if cid == "" {
				cid = config.NewConnectionID()
			}
			if !truthy(cfg["api_key_env"]) && !truthy(cfg["gateway"]) && cid != "current" &&
				provider != config.ProviderCopilot && cfg["auth"] != "google" {
				cfg["api_key_env"] = "FREEHAND_CONNECTION_" + strings.ToUpper(cid) + "_API_KEY"
			}
			b, _ := json.Marshal(cfg)
			cdoc, _ := config.ParseDoc(b)
			previous := profile(cid)
			if !previous.Exists() {
				checkRequired = true
			} else {
				pdoc, _ := config.ParseDoc([]byte(previous.Get("config").Raw))
				checkRequired = config.IdentityOf(pdoc) != config.IdentityOf(cdoc) || key != "" || removeKey
			}
			if key != "" || removeKey {
				env := cdoc.GetPath(config.Path("gateway", "api_key_env")).String()
				if env == "" {
					env = docStr(cdoc, "api_key_env")
				}
				if env == "" {
					env = config.DefaultsOf(provider).APIKeyEnv
				}
				store := auth.NewStore()
				if key != "" {
					_, err = store.SetAPIKey(env, strings.TrimSpace(key))
				} else {
					_, err = store.RemoveAPIKey(env)
				}
				if err != nil {
					return err
				}
			}
			if cid == active {
				for _, k := range config.ConnectionSettings {
					data.Delete(k)
				}
				if err := data.Update(cdoc); err != nil {
					return err
				}
			}
			p := config.NewDoc()
			_ = p.Set("name", name)
			_ = p.SetRaw("config", b)
			if pm := previous.Get("models"); pm.IsArray() && len(pm.Array()) > 0 {
				_ = p.SetRaw("models", []byte(pm.Raw))
			}
			if err := data.SetRawPath(config.Path("connections", cid), p.Bytes()); err != nil {
				return err
			}
			if req["default"] == true {
				if err := config.Activate(data, cid); err != nil {
					return err
				}
			}
		case "activate":
			need(cid != "", "Choose a connection.")
			pc := profile(cid).Get("config")
			cdoc, _ := config.ParseDoc([]byte(pc.Raw))
			if m, ok := req["model"]; ok && m != nil {
				ms, isStr := m.(string)
				need(isStr && len(strings.TrimSpace(ms)) > 0 && len([]rune(strings.TrimSpace(ms))) <= 200,
					"Choose a model (1–200 characters).")
				_ = cdoc.Set("model", strings.TrimSpace(ms))
				if err := data.SetRawPath(config.Path("connections", cid, "config"), cdoc.Bytes()); err != nil {
					return err
				}
			}
			provider := docStr(cdoc, "provider")
			if provider == "" {
				provider = config.ProviderResponses
			}
			need(truthyResult(cdoc.Get("model")) || session.DefaultModels[provider] != "",
				"Choose a default model before using this connection for new conversations.")
			if err := config.Activate(data, cid); err != nil {
				return err
			}
		case "models":
			if len(models) > 0 {
				_ = data.SetPath(config.Path("connections", cid, "models"), models)
			} else {
				data.DeletePath(config.Path("connections", cid, "models"))
			}
		default:
			need(cid != "" && cid != active, "Choose another default connection before deleting this one.",
				http.StatusConflict)
			need(req["confirm"] == true, "Confirm connection removal.")
			data.DeletePath(config.Path("connections", cid))
		}
		if err := config.WriteSettings(data); err != nil {
			need(false, "Could not save the connection. A submitted credential change may already be saved; "+
				"check disk permissions and try again.", http.StatusInternalServerError)
		}
		return nil
	})
	if err != nil {
		return nil, benchErr(err)
	}
	return map[string]any{"id": cid, "ok": true, "check_required": checkRequired}, nil
}

func benchFailCode(status int, msg, code string) *workbench.Error {
	return &workbench.Error{Msg: msg, Status: status, Code: code}
}

// benchErr turns a refused connection change into the workbench's error shape.
func benchErr(err error) error {
	var ce *config.Error
	if errors.As(err, &ce) {
		return benchFail(ce.Status, ce.Msg)
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return benchFail(ae.Status, ae.Msg)
	}
	var we *workbench.Error
	if errors.As(err, &we) {
		return we
	}
	return benchFail(http.StatusBadRequest, err.Error())
}
