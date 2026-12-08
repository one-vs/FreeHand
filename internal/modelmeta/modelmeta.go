// Package modelmeta holds offline model capabilities: context windows, output
// limits, input modalities and the reasoning effort levels each service accepts
// for a model. A copy of the model catalog ships with the binary; models.json in
// the home directory (a model listing or a catalog sync) takes precedence.
package modelmeta

import (
	_ "embed"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
)

//go:embed model-metadata.json
var bundledJSON []byte

// Levels are the reasoning effort levels in order; "none" turns thinking off
// where a model allows it.
var Levels = []string{"none", "low", "medium", "high", "xhigh", "max"}

// DefaultEfforts are offered for a model whose levels are not published.
var DefaultEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// hostProviders maps an API host (or a suffix of it) to the catalog's provider
// names that publish levels for it, tried in order.
var hostProviders = [][2]string{
	{"api.openai.com", "openai"}, {"chatgpt.com", "openai"}, {"api.anthropic.com", "anthropic"},
	{"generativelanguage.googleapis.com", "google"}, {"api.x.ai", "xai"}, {"api.groq.com", "groq"},
	{"api.mistral.ai", "mistral"}, {"amazonaws.com", "amazon-bedrock"}, {"openai.azure.com", "azure"},
	{"services.ai.azure.com", "azure-cognitive-services"}, {"services.ai.azure.com", "azure"},
	{"aiplatform.googleapis.com", "google-vertex"},
	{"aiplatform.googleapis.com", "google-vertex-anthropic"},
}

// Meta is what is known of a model. Zero fields are unknown.
type Meta struct {
	ContextWindow   int64
	MaxOutputTokens int64
	InputModalities []string
	Reasoning       *bool
}

// Clean keeps only well-formed capability fields of a JSON object.
func Clean(v gjson.Result) Meta {
	var m Meta
	if !v.IsObject() {
		return m
	}
	m.ContextWindow = limit(v.Get("context_window"))
	m.MaxOutputTokens = limit(v.Get("max_output_tokens"))
	if mods := v.Get("input_modalities"); mods.IsArray() {
		set := map[string]bool{}
		ok := len(mods.Array()) > 0
		for _, x := range mods.Array() {
			if x.Type != gjson.String || x.Str == "" {
				ok = false
				break
			}
			set[x.Str] = true
		}
		if ok {
			for k := range set {
				m.InputModalities = append(m.InputModalities, k)
			}
			sort.Strings(m.InputModalities)
		}
	}
	if r := v.Get("reasoning"); r.IsBool() {
		b := r.Bool()
		m.Reasoning = &b
	}
	return m
}

func limit(v gjson.Result) int64 {
	if v.Type != gjson.Number || strings.ContainsAny(v.Raw, ".eE") {
		return 0
	}
	n := v.Int()
	if n <= 0 || n > 100_000_000 {
		return 0
	}
	return n
}

// Merge overlays the known fields of o on m.
func (m Meta) Merge(o Meta) Meta {
	if o.ContextWindow != 0 {
		m.ContextWindow = o.ContextWindow
	}
	if o.MaxOutputTokens != 0 {
		m.MaxOutputTokens = o.MaxOutputTokens
	}
	if o.InputModalities != nil {
		m.InputModalities = o.InputModalities
	}
	if o.Reasoning != nil {
		m.Reasoning = o.Reasoning
	}
	return m
}

var (
	bundleOnce    sync.Once
	bundleModels  gjson.Result
	bundleEfforts map[string]map[string]string
)

func bundle() {
	bundleOnce.Do(func() {
		r := gjson.ParseBytes(bundledJSON)
		bundleModels = r.Get("models")
		bundleEfforts = CleanEfforts(r.Get("efforts"))
	})
}

// Lookup is the bundled metadata of a model.
func Lookup(model string) Meta {
	bundle()
	if model == "" {
		return Meta{}
	}
	return Clean(bundleModels.Get(gjson.Escape(model)))
}

// BundledEfforts is the bundled {service: {model: levels}} table.
func BundledEfforts() map[string]map[string]string {
	bundle()
	return bundleEfforts
}

func isLevel(s string) bool {
	for _, l := range Levels {
		if l == s {
			return true
		}
	}
	return false
}

// CleanEfforts reads a {service: {model: "levels"}} object, dropping malformed entries.
func CleanEfforts(v gjson.Result) map[string]map[string]string {
	out := map[string]map[string]string{}
	if !v.IsObject() {
		return out
	}
	v.ForEach(func(svc, models gjson.Result) bool {
		if !models.IsObject() {
			return true
		}
		m := map[string]string{}
		models.ForEach(func(name, levels gjson.Result) bool {
			if levels.Type != gjson.String {
				return true
			}
			for _, l := range strings.Fields(levels.Str) {
				if !isLevel(l) {
					return true
				}
			}
			m[name.String()] = levels.Str
			return true
		})
		out[svc.String()] = m
		return true
	})
	return out
}

// Efforts is the levels the service at apiBase publishes for model: an empty
// non-nil slice when they cannot be set, nil when unknown.
func Efforts(tables []map[string]map[string]string, apiBase, model string) []string {
	u, err := url.Parse(apiBase)
	host := ""
	if err == nil {
		host = strings.ToLower(u.Hostname())
	}
	if host == "" || model == "" {
		return nil
	}
	var services []string
	for _, hp := range hostProviders {
		if host == hp[0] || strings.HasSuffix(host, "."+hp[0]) {
			services = append(services, hp[1])
		}
	}
	services = append(services, host)
	plain, _, _ := strings.Cut(model, "@")
	bare := plain
	if i := strings.LastIndex(bare, "/"); i >= 0 {
		bare = bare[i+1:]
	}
	var names []string
	seen := map[string]bool{}
	for _, n := range []string{model, plain, bare, plain + "@default"} {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, table := range tables {
		for _, svc := range services {
			found := table[svc]
			for _, n := range names {
				if lv, ok := found[n]; ok {
					f := strings.Fields(lv)
					if f == nil {
						f = []string{}
					}
					return f
				}
			}
		}
	}
	return nil
}

// FitEffort is the offered level nearest to effort, a higher one on a tie;
// thinking is never turned off in its place. def is the level assumed for an
// effort that is not a level.
func FitEffort(effort any, efforts []string, def string) any {
	if len(efforts) == 0 {
		return effort
	}
	s, isStr := effort.(string)
	for _, e := range efforts {
		if isStr && e == s {
			return effort
		}
	}
	idx := func(x string) int {
		for i, l := range Levels {
			if l == x {
				return i
			}
		}
		return -1
	}
	at := -1
	if isStr {
		at = idx(s)
	}
	if at < 0 {
		at = idx(def)
	}
	var choices []string
	for _, e := range efforts {
		if e != "none" {
			choices = append(choices, e)
		}
	}
	if len(choices) == 0 {
		choices = efforts
	}
	best, bestD, bestI := "", 1<<30, -1
	for _, e := range choices {
		i := idx(e)
		d := i - at
		if d < 0 {
			d = -d
		}
		if d < bestD || (d == bestD && i > bestI) {
			best, bestD, bestI = e, d, i
		}
	}
	return best
}

// ---- catalog sync ------------------------------------------------------------------------------------------- //

// Build turns a models.dev-style catalog into {model: capabilities}: exact IDs,
// plus bare aliases that cannot shadow an exact ID; the smallest limit a host
// reports wins.
func Build(catalog gjson.Result) map[string]map[string]any {
	groups := map[string][]Meta{}
	var order []string
	catalog.ForEach(func(_, prov gjson.Result) bool {
		models := prov.Get("models")
		if !models.IsObject() {
			return true
		}
		models.ForEach(func(name, info gjson.Result) bool {
			n := name.String()
			if n == "" || !info.IsObject() {
				return true
			}
			m := capabilities(info)
			if m.empty() {
				return true
			}
			if _, ok := groups[n]; !ok {
				order = append(order, n)
			}
			groups[n] = append(groups[n], m)
			return true
		})
		return true
	})
	aliases := map[string][]Meta{}
	for _, n := range order {
		bare := n
		if i := strings.LastIndex(bare, "/"); i >= 0 {
			bare = bare[i+1:]
		}
		if _, exact := groups[bare]; bare != "" && !exact {
			aliases[bare] = append(aliases[bare], groups[n]...)
		}
	}
	out := map[string]map[string]any{}
	for _, src := range []map[string][]Meta{groups, aliases} {
		for name, entries := range src {
			var merged Meta
			for _, e := range entries {
				if e.ContextWindow != 0 && (merged.ContextWindow == 0 || e.ContextWindow < merged.ContextWindow) {
					merged.ContextWindow = e.ContextWindow
				}
				if e.MaxOutputTokens != 0 && (merged.MaxOutputTokens == 0 || e.MaxOutputTokens < merged.MaxOutputTokens) {
					merged.MaxOutputTokens = e.MaxOutputTokens
				}
			}
			var inter map[string]bool
			for _, e := range entries {
				if e.InputModalities == nil {
					continue
				}
				cur := map[string]bool{}
				for _, x := range e.InputModalities {
					if inter == nil || inter[x] {
						cur[x] = true
					}
				}
				inter = cur
			}
			if inter != nil {
				merged.InputModalities = []string{}
				for k := range inter {
					merged.InputModalities = append(merged.InputModalities, k)
				}
				sort.Strings(merged.InputModalities)
				if len(merged.InputModalities) == 0 {
					merged.InputModalities = nil
				}
			}
			var rs []bool
			for _, e := range entries {
				if e.Reasoning != nil {
					rs = append(rs, *e.Reasoning)
				}
			}
			if len(rs) > 0 {
				all := true
				for _, r := range rs {
					all = all && r
				}
				merged.Reasoning = &all
			}
			out[name] = merged.Map()
		}
	}
	return out
}

func (m Meta) empty() bool {
	return m.ContextWindow == 0 && m.MaxOutputTokens == 0 && m.InputModalities == nil && m.Reasoning == nil
}

// Map is the JSON object of the known fields.
func (m Meta) Map() map[string]any {
	out := map[string]any{}
	if m.ContextWindow != 0 {
		out["context_window"] = m.ContextWindow
	}
	if m.MaxOutputTokens != 0 {
		out["max_output_tokens"] = m.MaxOutputTokens
	}
	if m.InputModalities != nil {
		out["input_modalities"] = m.InputModalities
	}
	if m.Reasoning != nil {
		out["reasoning"] = *m.Reasoning
	}
	return out
}

func capabilities(info gjson.Result) Meta {
	obj := map[string]any{}
	lim := info.Get("limit")
	if lim.IsObject() {
		if v := lim.Get("context"); v.Exists() {
			obj["context_window"] = json.RawMessage(v.Raw)
		}
		if v := lim.Get("output"); v.Exists() {
			obj["max_output_tokens"] = json.RawMessage(v.Raw)
		}
	}
	if mods := info.Get("modalities"); mods.IsObject() {
		if v := mods.Get("input"); v.Exists() {
			obj["input_modalities"] = json.RawMessage(v.Raw)
		}
	}
	if v := info.Get("reasoning"); v.Exists() {
		obj["reasoning"] = json.RawMessage(v.Raw)
	}
	raw, _ := json.Marshal(obj)
	return Clean(gjson.ParseBytes(raw))
}

// EffortLevels is a model's levels from its catalog reasoning_options as one
// string; ok is false when unknown. A model that only toggles thinking gets
// "none high".
func EffortLevels(options gjson.Result) (string, bool) {
	if !options.IsArray() {
		return "", false
	}
	opts := options.Array()
	if len(opts) == 0 {
		return "", true
	}
	levels := map[string]bool{}
	toggle, known := false, false
	for _, o := range opts {
		switch {
		case o.Get("type").String() == "effort" && o.Get("values").IsArray():
			known = true
			for _, v := range o.Get("values").Array() {
				if isLevel(v.String()) && v.Type == gjson.String {
					levels[v.Str] = true
				}
			}
		case o.Get("type").String() == "toggle":
			known, toggle = true, true
		}
	}
	if !known {
		return "", false
	}
	if toggle {
		levels["none"] = true
		if len(levels) == 1 {
			levels["high"] = true
		}
	}
	var out []string
	for _, l := range Levels {
		if levels[l] {
			out = append(out, l)
		}
	}
	return strings.Join(out, " "), true
}

// BuildEfforts is {service: {model: levels}} of a catalog, the service being the
// host of a provider's API address or, without one, the provider's name.
func BuildEfforts(catalog gjson.Result) map[string]map[string]string {
	type kv struct {
		name string
		prov gjson.Result
	}
	var provs []kv
	catalog.ForEach(func(k, v gjson.Result) bool {
		provs = append(provs, kv{k.String(), v})
		return true
	})
	sort.Slice(provs, func(i, j int) bool { return provs[i].name < provs[j].name })
	out := map[string]map[string]string{}
	for _, p := range provs {
		models := p.prov.Get("models")
		if !models.IsObject() {
			continue
		}
		svc := p.name
		if api := p.prov.Get("api"); api.Type == gjson.String {
			if u, err := url.Parse(api.Str); err == nil && u.Hostname() != "" {
				svc = strings.ToLower(u.Hostname())
			}
		}
		table := out[svc]
		if table == nil {
			table = map[string]string{}
			out[svc] = table
		}
		models.ForEach(func(name, info gjson.Result) bool {
			lv, ok := EffortLevels(info.Get("reasoning_options"))
			if !ok || name.Type != gjson.String {
				return true
			}
			if prev, dup := table[name.Str]; dup {
				var both []string
				for _, v := range strings.Fields(prev) {
					for _, w := range strings.Fields(lv) {
						if v == w {
							both = append(both, v)
						}
					}
				}
				lv = strings.Join(both, " ")
			}
			table[name.Str] = lv
			return true
		})
	}
	for k, v := range out {
		if len(v) == 0 {
			delete(out, k)
		}
	}
	return out
}
