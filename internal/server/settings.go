package server

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// pageSettings is what the page may change in config.json, and the values each
// takes (nil: back to the default).
var pageSettings = map[string][]any{
	"show_thinking":    {nil, "titles", "full", "off"},
	"web_theme":        {nil, "system", "light", "dark"},
	"notify":           {nil, "bell", "system", "off"},
	"progress_updates": {nil, false, true},
	"next_question":    {nil, false, true},
}

var settingsOrder = []string{"show_thinking", "web_theme", "notify", "progress_updates", "next_question"}

// keyService is a service signed with an API key.
type keyService struct{ id, label, name, provider, env string }

func keyServices() []keyService {
	var out []keyService
	for _, s := range config.Services {
		if s.APIKeyEnv != "" {
			out = append(out, keyService{s.ID, s.Label + " API key", s.Label, s.Provider, s.APIKeyEnv})
		}
	}
	return out
}

func keyServiceByID(id string) (keyService, bool) {
	for _, k := range keyServices() {
		if k.id == id {
			return k, true
		}
	}
	return keyService{}, false
}

// signin is the ChatGPT sign-in under way, if any.
type signin struct {
	mu    sync.Mutex
	state map[string]any
}

func (g *signin) view() map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[string]any{}
	for _, k := range []string{"url", "error", "done", "code", "service"} {
		out[k] = g.state[k]
	}
	return out
}

// credentials is every credential Freehand could use; never the credentials themselves.
func credentials() []map[string]any {
	store := auth.NewStore()
	acct, _ := store.Active()
	signedIn := acct != nil && acct.RefreshToken != ""
	source, detail := "", ""
	if signedIn {
		source, detail = "sign-in", acct.Email
	}
	rows := []map[string]any{{"id": "chatgpt", "label": "ChatGPT", "present": signedIn, "source": source,
		"detail": detail, "primary": true, "name": "ChatGPT"}}
	rows = append(rows, map[string]any{"id": "copilot", "name": "GitHub Copilot", "label": "GitHub Copilot",
		"present": false, "source": "", "detail": "", "provider": "copilot", "primary": true})
	saved := store.APIKeys()
	for _, k := range keyServices() {
		src := ""
		if os.Getenv(k.env) != "" {
			src = "environment"
		} else if saved[k.env] != "" {
			src = "saved"
		}
		rows = append(rows, map[string]any{"id": k.id, "label": k.label, "name": k.name, "present": src != "",
			"source": src, "detail": k.env, "provider": k.provider, "primary": k.id == "openai" || k.id == "anthropic"})
	}
	google := auth.GoogleProblem() == ""
	for _, s := range config.Services {
		if s.Auth == "google" {
			src := ""
			if google {
				src = "sign-in"
			}
			rows = append(rows, map[string]any{"id": s.ID, "label": s.Label, "name": s.Label, "present": google,
				"source": src, "detail": "Google Cloud sign-in", "provider": s.Provider, "primary": false})
		}
	}
	return rows
}

// planSigns reports whether the ChatGPT sign-in signs a config's calls.
func planSigns(cfg *config.Doc) bool {
	provider := cfg.String("provider")
	if provider == "" {
		provider = config.ProviderResponses
	}
	if provider != config.ProviderResponses {
		return false
	}
	mode := cfg.String("auth")
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" {
		return mode == "chatgpt"
	}
	def := config.DefaultsOf(config.ProviderResponses)
	base := cfg.String("api_base")
	if base == "" {
		base = def.APIBase
	}
	if strings.TrimRight(base, "/") != strings.TrimRight(def.APIBase, "/") {
		return false
	}
	if env := cfg.String("api_key_env"); env != "" && env != def.APIKeyEnv && auth.APIKey(env) != "" {
		return false
	}
	return auth.NewStore().HasLogin()
}

// currentService is which row of credentials new sessions use: nil for a
// gateway or an endpoint of the person's own.
func currentService(s *config.Doc) any {
	if gw := s.Get("gateway"); gw.Exists() && gw.Type != gjson.Null {
		return nil
	}
	name := s.String("provider")
	if name == "" {
		name = config.ProviderResponses
	}
	switch name {
	case config.ProviderResponses, config.ProviderChat, config.ProviderAnthropic:
	case "copilot":
		return "copilot"
	default:
		return nil
	}
	own := strings.TrimRight(config.DefaultsOf(name).APIBase, "/")
	base := strings.TrimRight(s.String("api_base"), "/")
	if base == "" {
		base = own
	}
	if name == config.ProviderResponses && base == own {
		if planSigns(s) {
			return "chatgpt"
		}
		return "openai"
	}
	if id := config.ServiceOf(name, base); id != "" {
		return id
	}
	return nil
}

// connectionCredential is how a config signs its requests.
func connectionCredential(cfg *config.Doc) map[string]any {
	provider := cfg.String("provider")
	if provider == "" {
		provider = config.ProviderResponses
	}
	mode := cfg.String("auth")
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
		env = cfg.String("api_key_env")
	}
	if env == "" {
		env = config.DefaultsOf(provider).APIKeyEnv
	}
	saved := auth.NewStore().APIKeys()[env] != ""
	src := ""
	switch {
	case mode == "none":
		src = "none"
	case planSigns(cfg):
		if auth.NewStore().HasLogin() {
			src = "sign-in"
		}
	case os.Getenv(env) != "":
		src = "environment"
	case saved:
		src = "saved"
	}
	return map[string]any{"source": src, "variable": env, "ready": src != "", "saved": saved}
}

// settings is what the settings panel shows.
func (s *Server) settings(cwd string, none bool) map[string]any {
	st := config.LoadSettings()
	provider := st.String("provider")
	if provider == "" {
		provider = config.ProviderResponses
	}
	start := cwd
	if none || start == "" {
		start = s.Cwd
	}
	fresh, _ := session.NewConfig(start, true, nil)
	if fresh == nil {
		fresh = config.NewDoc()
	}
	values := map[string]any{}
	for _, k := range settingsOrder {
		values[k] = jsonValue(st.Get(k))
	}
	mcp := []any{}
	servers := st.Get("mcp_servers")
	servers.ForEach(func(k, v gjson.Result) bool {
		kind, target := "command", ""
		if v.Get("url").Exists() {
			kind, target = "url", v.Get("url").String()
		} else {
			parts := []string{v.Get("command").String()}
			for _, a := range v.Get("args").Array() {
				parts = append(parts, a.String())
			}
			target = strings.Join(parts, " ")
		}
		mcp = append(mcp, map[string]any{"name": k.String(), "target": target, "kind": kind})
		return true
	})
	skillsAt, project := home.Dir(), false
	if !none && cwd != "" {
		skillsAt = cwd
		t, ok := session.Trust(cwd)
		project = ok && t
	}
	skills := []any{}
	for _, sk := range session.Skills(skillsAt, project) {
		skills = append(skills, map[string]any{"name": sk.Name, "description": sk.Description, "path": sk.Path,
			"model_invocation": sk.ModelInvocation})
	}
	var instructions any
	if u := session.UserFile(); u != "" {
		instructions = u
	}
	active := st.String("active_connection")
	return map[string]any{"credentials": credentials(), "signin": s.signin.view(), "provider": provider,
		"model": jsonValue(fresh.Get("model")), "current": currentService(st),
		"gateway":               st.Get("gateway").Exists() && st.Get("gateway").Type != gjson.Null,
		"api_base":              jsonValue(st.Get("api_base")),
		"connection_name":       jsonValue(st.GetPath("connections." + gjsonEscape(active) + ".name")),
		"connection_credential": connectionCredential(st), "values": values, "mcp": mcp, "skills": skills,
		"instructions": instructions, "home": home.Dir(), "version": agent.Version,
		"paths": map[string]any{"config": config.SettingsPath(), "sessions": session.Dir()}}
}

func gjsonEscape(k string) string {
	var b strings.Builder
	for _, r := range k {
		if strings.ContainsRune(`.*?|#@\!=<>%`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return "\x00"
	}
	return b.String()
}

// preset is the settings that pick service out of the others on its provider.
func preset(service string) (*config.Doc, error) {
	d := config.NewDoc()
	switch service {
	case "chatgpt":
		_ = d.Set("auth", "auto")
		return d, nil
	case "openai":
		_ = d.Set("auth", "api_key")
		return d, nil
	}
	d, err := config.ServiceSettings(service, nil, "")
	if err != nil {
		return nil, apiErr(http.StatusBadRequest, err.Error()+" Add it in Settings → Models.")
	}
	return d, nil
}

// saveKey keeps an API key typed into the page. The only credential there is
// (or, with makeDefault, the one named) becomes what new sessions use.
func saveKey(service, key string, makeDefault bool) error {
	k, ok := keyServiceByID(service)
	if !ok || strings.TrimSpace(key) == "" {
		return apiErr(http.StatusBadRequest, "No key was given.")
	}
	store := auth.NewStore()
	others := store.HasLogin()
	for _, o := range keyServices() {
		if auth.APIKey(o.env) != "" {
			others = true
		}
	}
	var p *config.Doc
	if makeDefault || !others {
		var err error
		if p, err = preset(service); err != nil {
			return err
		}
	}
	if _, err := store.SetAPIKey(k.env, strings.TrimSpace(key)); err != nil {
		return err
	}
	if p != nil {
		_, err := config.SetDefaultProvider(k.provider, p)
		return err
	}
	return nil
}

func useService(service string) error {
	switch service {
	case "copilot":
		_, err := config.SetDefaultProvider("copilot", nil)
		return err
	case "chatgpt":
		p, _ := preset(service)
		_, err := config.SetDefaultProvider(config.ProviderResponses, p)
		return err
	}
	k, ok := keyServiceByID(service)
	if !ok {
		return apiErr(http.StatusBadRequest, "Unknown service '"+service+"'.")
	}
	p, err := preset(service)
	if err != nil {
		return err
	}
	_, err = config.SetDefaultProvider(k.provider, p)
	return err
}

func signOut(service string) error {
	store := auth.NewStore()
	if k, ok := keyServiceByID(service); ok {
		_, err := store.RemoveAPIKey(k.env)
		return err
	}
	if service == "chatgpt" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := store.Logout(ctx)
		return err
	}
	return apiErr(http.StatusBadRequest, "There is no such credential.")
}

// signIn starts the ChatGPT sign-in: the browser part happens at the address
// returned, and settings says when it is done.
func (s *Server) signIn() map[string]any {
	state := map[string]any{"url": nil, "error": nil, "done": false}
	ready := make(chan struct{})
	var once sync.Once
	s.signin.mu.Lock()
	s.signin.state = state
	s.signin.mu.Unlock()
	set := func(k string, v any) {
		s.signin.mu.Lock()
		state[k] = v
		s.signin.mu.Unlock()
	}
	go func() {
		_, _, err := auth.NewStore().Login(context.Background(), auth.LoginOptions{
			OpenBrowser: func(url string) error {
				set("url", url)
				once.Do(func() { close(ready) })
				return nil
			},
			Notify: func(string) {},
		})
		if err != nil {
			msg := err.Error()
			if msg == "" {
				msg = "sign-in failed"
			}
			set("error", msg)
		} else {
			set("done", true)
		}
		once.Do(func() { close(ready) })
	}()
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
	}
	return s.signin.view()
}

// setSetting changes one of the page's own settings.
func setSetting(key string, value any) error {
	allowed, ok := pageSettings[key]
	good := false
	for _, v := range allowed {
		if v == value {
			good = true
		}
	}
	if !ok || !good {
		return apiErr(http.StatusBadRequest, key+" cannot be set to that here.")
	}
	return config.UpdateSettings(func(d *config.Doc) error {
		if value == nil {
			d.Delete(key)
			return nil
		}
		return d.Set(key, value)
	})
}
