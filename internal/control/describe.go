package control

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// The words an interface shows around a conversation: which service it talks to,
// how its requests are signed, what it cost, and an opaque identity of its model
// picker.

func cfgStr(cfg *config.Doc, key string) string {
	if cfg == nil {
		return ""
	}
	v := cfg.Get(key)
	if !v.Exists() || v.Type == gjson.Null {
		return ""
	}
	if v.Type == gjson.String {
		return v.String()
	}
	return v.Raw
}

func providerOf(cfg *config.Doc) string {
	if p := cfgStr(cfg, "provider"); p != "" {
		return p
	}
	return config.ProviderResponses
}

// PlanSigns reports whether the ChatGPT sign-in signs requests made with cfg: only
// OpenAI's own address gets it, and not when cfg names a key of its own.
func PlanSigns(cfg *config.Doc) bool {
	if providerOf(cfg) != config.ProviderResponses {
		return false
	}
	mode := cfgStr(cfg, "auth")
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" {
		return mode == "chatgpt"
	}
	def := config.DefaultsOf(config.ProviderResponses)
	base := cfgStr(cfg, "api_base")
	if base == "" {
		base = def.APIBase
	}
	if strings.TrimRight(base, "/") != strings.TrimRight(def.APIBase, "/") {
		return false
	}
	if env := cfgStr(cfg, "api_key_env"); env != "" && env != def.APIKeyEnv && auth.APIKey(env) != "" {
		return false
	}
	return auth.NewStore().HasLogin()
}

func hostOf(base string) string {
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		return u.Host
	}
	return "the server"
}

func ownBase(provider string) string {
	return strings.TrimRight(config.DefaultsOf(provider).APIBase, "/")
}

// ServiceText names the service a session's requests go to, for the sidebar. kind
// is the credential its last call was signed with ("" before any call).
func ServiceText(cfg *config.Doc, kind string) string {
	provider := providerOf(cfg)
	base := strings.TrimRight(cfgStr(cfg, "api_base"), "/")
	own := ownBase(provider)
	if provider == config.ProviderCopilot {
		return "GitHub Copilot"
	}
	if base != "" && own != "" && base != own {
		return hostOf(base)
	}
	if provider == config.ProviderAnthropic {
		return "Anthropic API"
	}
	if provider == config.ProviderChat {
		for _, s := range config.Services {
			if s.Provider == provider && strings.TrimRight(s.APIBase, "/") == base {
				return s.Label + " API"
			}
		}
		if base != "" {
			return hostOf(base)
		}
		return "No service set"
	}
	if kind == "chatgpt" || (kind == "" && PlanSigns(cfg)) {
		return "ChatGPT plan"
	}
	return "OpenAI API"
}

func keyText(env string) string {
	if env != "" && os.Getenv(env) != "" {
		return env + " in the environment"
	}
	if env != "" && auth.APIKey(env) != "" {
		return env + " saved"
	}
	return ""
}

// PlanText says how a session signs its requests, in /status's words.
func PlanText(cfg *config.Doc, meta gjson.Result) string {
	provider := providerOf(cfg)
	env := cfgStr(cfg, "api_key_env")
	base := strings.TrimRight(cfgStr(cfg, "api_base"), "/")
	own := ownBase(provider)
	via := ""
	if base != "" && own != "" && base != own {
		via = " via " + hostOf(base)
	}
	switch provider {
	case config.ProviderAnthropic:
		if k := keyText(env); k != "" {
			return "Anthropic API" + via + " · " + k
		}
		return "Anthropic API · no key: freehand login anthropic"
	case config.ProviderCopilot:
		return "Using GitHub Copilot subscription (official SDK)"
	case config.ProviderChat:
		b := cfgStr(cfg, "api_base")
		if b == "" {
			b = "set api_base"
		}
		k := keyText(env)
		if k == "" {
			k = "no API key"
		}
		return b + " · " + k
	}
	kind := meta.Get("auth").String()
	if kind == "chatgpt" || (kind == "" && PlanSigns(cfg)) {
		return "Using ChatGPT plan · Manage usage: " + auth.UsageURL
	}
	if k := keyText(env); k != "" {
		return "Using " + k + via
	}
	if kind == "api_key" {
		return "Using an API key" + via
	}
	return "Not signed in: /login, or set OPENAI_API_KEY"
}

// AccountText is PlanText in the page's words: a service of its own address that
// needs no key is not "not signed in", and sign-in happens under Settings.
func AccountText(cfg *config.Doc, meta gjson.Result) string {
	text := PlanText(cfg, meta)
	if session.CredentialsProblem(cfg) == "" && (strings.HasPrefix(text, "Not signed in") ||
		strings.HasSuffix(text, "no API key")) {
		b := cfgStr(cfg, "api_base")
		if b == "" {
			b = "the configured service"
		}
		return "Using " + b
	}
	text = strings.ReplaceAll(text, "/login, or set", "sign in under Settings, or set")
	return strings.ReplaceAll(text, "no key: freehand login anthropic", "no key: add one under Settings")
}

// CostText is a session's cost so far ("" when unknown or before any input).
func CostText(meta gjson.Result, long bool) string {
	if k := meta.Get("cost_known"); k.Exists() && !k.Bool() {
		return ""
	}
	if meta.Get("input_tokens").Float() == 0 {
		return ""
	}
	cost := fmt.Sprintf("$%.2f", meta.Get("cost_usd").Float())
	if meta.Get("auth").String() == "chatgpt" {
		if long {
			return "≈" + cost + " at API prices"
		}
		return "≈" + cost
	}
	return cost
}

// ModelsScope is an opaque identity of a model picker: a connection edit makes the
// page drop its lists without the page learning the connection's details.
func ModelsScope(cfg *config.Doc) string {
	conn := cfgStr(cfg, "connection_id")
	if conn == "" {
		conn = "current"
	}
	var key []string
	if gw := cfg.Get("gateway"); truthyJSON(gw) {
		key = []string{"gateway", jsonText(gw.Get("api_base")), jsonText(gw.Get("api_key_env")), pyDumps(gw, true)}
	} else {
		a := cfgStr(cfg, "auth")
		if a == "" {
			a = "auto"
		}
		key = []string{providerOf(cfg), cfgStr(cfg, "api_base"), cfgStr(cfg, "api_key_env"), a}
	}
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(pyQuoted(conn))
	b.WriteString(", [")
	for i, k := range key {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyQuoted(k))
	}
	b.WriteString("]]")
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// jsonText is str() of a value: "" when absent, null or empty.
func jsonText(v gjson.Result) string {
	if !truthyJSON(v) {
		return ""
	}
	if v.Type == gjson.String {
		return v.Str
	}
	return pyDumps(v, false)
}

// pyQuoted writes s as a JSON string with every non-ASCII character escaped.
func pyQuoted(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || r > 0x7e:
			if r > 0xffff {
				hi, lo := utf16.EncodeRune(r)
				fmt.Fprintf(&b, `\u%04x\u%04x`, hi, lo)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// pyDumps writes v with ", " and ": " separators, keys sorted when sortKeys.
func pyDumps(v gjson.Result, sortKeys bool) string {
	switch {
	case v.Type == gjson.String:
		return pyQuoted(v.Str)
	case v.Type == gjson.True:
		return "true"
	case v.Type == gjson.False:
		return "false"
	case v.Type == gjson.Null || !v.Exists():
		return "null"
	case v.Type == gjson.Number:
		if _, err := strconv.ParseInt(v.Raw, 10, 64); err == nil {
			return v.Raw
		}
		f := strconv.FormatFloat(v.Num, 'g', -1, 64)
		if !strings.ContainsAny(f, ".eIN") {
			f += ".0"
		}
		return f
	case v.IsArray():
		parts := []string{}
		for _, e := range v.Array() {
			parts = append(parts, pyDumps(e, sortKeys))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	var keys []string
	vals := map[string]gjson.Result{}
	v.ForEach(func(k, val gjson.Result) bool {
		if _, seen := vals[k.String()]; !seen {
			keys = append(keys, k.String())
		}
		vals[k.String()] = val
		return true
	})
	if sortKeys {
		sort.Strings(keys)
	}
	parts := []string{}
	for _, k := range keys {
		parts = append(parts, pyQuoted(k)+": "+pyDumps(vals[k], sortKeys))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
