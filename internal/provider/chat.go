package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ChatProvider speaks OpenAI-compatible Chat Completions (OpenRouter, Gemini,
// DeepSeek, Kimi, Qwen, Mistral, vLLM, Ollama, ...). The transcript is the
// "messages" list without the system message, which is the prompt.
type ChatProvider struct {
	Client *http.Client // nil: DefaultClient

	mu              sync.Mutex
	noStreamOptions bool // the service rejected stream_options once
}

// NewChat returns the Chat Completions provider.
func NewChat() *ChatProvider { return &ChatProvider{} }

// Format implements Provider.
func (p *ChatProvider) Format() string { return Chat }

// Steer implements Provider: Chat Completions cannot be steered.
func (p *ChatProvider) Steer(context.Context, string) error { return ErrUnsupported }

var (
	interleavedHosts = []string{"deepseek.com", "moonshot.ai", "moonshot.cn", "kimi.ai", "kimi.com", "bigmodel.cn", "z.ai",
		"minimax.io", "minimax.cn", "minimaxi.com", "aliyuncs.com", "qwencloud.com"}
	fillEmptyHosts = []string{"deepseek.com", "moonshot.ai", "moonshot.cn", "kimi.ai", "kimi.com", "bigmodel.cn", "z.ai"}
	interleavedRe  = regexp.MustCompile(`(?i)^(?:deepseek-(?:reasoner|r\d|v3\.2|v[4-9]|flash)|kimi-k[2-9]|glm-(?:4\.[5-9]|[5-9])|` +
		`minimax-m[2-9]|qwen[3-9]|qwq)`)
	fillEmptyRe   = regexp.MustCompile(`^(?:deepseek-(?:reasoner|r\d|v[4-9])|kimi-k[2-9]|glm-)`)
	glmAlwaysRe   = regexp.MustCompile(`^glm-(?:5\.[3-9]|[6-9])`)
	mistralModels = []string{"mistral", "codestral", "devstral", "ministral", "pixtral"}
	reasoningKeys = []string{"reasoning_content", "reasoning", "reasoning_details"}
)

func hasSuffixAny(s string, suffixes ...string) bool {
	for _, x := range suffixes {
		if strings.HasSuffix(s, x) {
			return true
		}
	}
	return false
}

func hasPrefixAny(s string, prefixes ...string) bool {
	for _, x := range prefixes {
		if strings.HasPrefix(s, x) {
			return true
		}
	}
	return false
}

// chatTarget: (lower-cased api_base host, lower-cased model, model slug without
// vendor prefix and @account).
func chatTarget(apiBase, model string) (host, raw, slug string) {
	if u, err := url.Parse(apiBase); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	raw = strings.ToLower(model)
	slug = raw[strings.LastIndex(raw, "/")+1:]
	slug, _, _ = strings.Cut(slug, "@")
	return host, raw, slug
}

// chatSendsReasoning: (send earlier reasoning back, fill an empty
// reasoning_content on tool-call turns). Services that think between tool calls
// expect their reasoning back (some reject a missing field); OpenRouter verifies
// reasoning_details; generic compatible servers often reject unknown fields.
func chatSendsReasoning(setting gjson.Result, host, slug string, items []json.RawMessage) (bool, bool) {
	interleaved := hasSuffixAny(host, interleavedHosts...) || interleavedRe.MatchString(slug)
	if !interleaved {
		for _, it := range items {
			if truthy(gjson.GetBytes(it, "reasoning_details")) {
				interleaved = true
				break
			}
		}
	}
	fill := hasSuffixAny(host, fillEmptyHosts...) || fillEmptyRe.MatchString(slug)
	switch {
	case setting.Type == gjson.True || (setting.Type == gjson.String && oneOf(setting.Str, "on", "true", "always")):
		return true, fill
	case setting.Type == gjson.False || (setting.Type == gjson.String && oneOf(setting.Str, "off", "false", "never")):
		return false, false
	}
	return interleaved || strings.Contains(host, "openrouter.ai"), fill
}

func oneOf(s string, vals ...string) bool {
	for _, v := range vals {
		if s == v {
			return true
		}
	}
	return false
}

type kv struct {
	k string
	v json.RawMessage
}

var (
	thinkingEnabled  = json.RawMessage(`{"type": "enabled"}`)
	thinkingDisabled = json.RawMessage(`{"type": "disabled"}`)
)

func thinking(off bool) json.RawMessage {
	if off {
		return thinkingDisabled
	}
	return thinkingEnabled
}

// chatEffort maps reasoning_effort to the service's own fields without changing
// the level. request_extra overrides these.
func chatEffort(effort gjson.Result, host, slug string) []kv {
	if !truthy(effort) {
		return nil
	}
	eff := effort.String()
	if effort.Type == gjson.True {
		eff = "True"
	}
	off := eff == "none" || eff == "off"
	e := jsonString(eff)
	noneOr := func() json.RawMessage {
		if off {
			return jsonString("none")
		}
		return e
	}
	switch {
	case strings.Contains(host, "openrouter.ai"):
		var o object
		o.set("effort", noneOr())
		return []kv{{"reasoning", o.bytes()}}
	case strings.HasSuffix(host, ".mistral.ai") && strings.HasPrefix(slug, "deepseek-v4"):
		return []kv{{"reasoning_effort", noneOr()}}
	case strings.HasSuffix(host, "deepseek.com") || hasPrefixAny(slug, "deepseek-reasoner", "deepseek-v3.2", "deepseek-v4"):
		if off {
			return []kv{{"thinking", thinkingDisabled}}
		}
		out := []kv{{"thinking", thinkingEnabled}}
		if hasPrefixAny(slug, "deepseek-v4", "deepseek-flash") {
			out = append(out, kv{"reasoning_effort", e})
		}
		return out
	case hasSuffixAny(host, "moonshot.ai", "moonshot.cn", "kimi.ai", "kimi.com") || hasPrefixAny(slug, "kimi-k2", "kimi-k3"):
		switch {
		case strings.HasPrefix(slug, "kimi-k3"):
			if off {
				return nil
			}
			return []kv{{"reasoning_effort", e}}
		case strings.HasPrefix(slug, "kimi-k2.7"):
			return []kv{{"thinking", thinkingEnabled}}
		case hasPrefixAny(slug, "kimi-k2.5", "kimi-k2.6"):
			return []kv{{"thinking", thinking(off)}}
		}
		return nil
	case hasSuffixAny(host, "bigmodel.cn", "z.ai") || hasPrefixAny(slug, "glm-4.5", "glm-4.6", "glm-4.7", "glm-5"):
		if glmAlwaysRe.MatchString(slug) { // always thinks; "disabled" is an error
			if off {
				return []kv{{"thinking", thinkingEnabled}}
			}
			return []kv{{"thinking", thinkingEnabled}, {"reasoning_effort", e}}
		}
		if strings.HasPrefix(slug, "glm-5.2") && !off {
			return []kv{{"thinking", thinkingEnabled}, {"reasoning_effort", e}}
		}
		return []kv{{"thinking", thinking(off)}}
	case slug == "minimax-m4" && oneOf(host, "api.minimax.io", "api.minimax.cn", "api.minimaxi.com"):
		if oneOf(eff, "low", "medium", "high", "xhigh", "max") {
			return []kv{{"reasoning_effort", e}}
		}
		return nil
	case hasSuffixAny(host, "minimax.io", "minimax.cn", "minimaxi.com") || hasPrefixAny(slug, "minimax-m2", "minimax-m3"):
		if strings.HasPrefix(slug, "minimax-m3.1") {
			if off {
				return nil
			}
			return []kv{{"reasoning_effort", e}}
		}
		if strings.HasPrefix(slug, "minimax-m3") {
			if off {
				return []kv{{"thinking", thinkingDisabled}}
			}
			return []kv{{"thinking", json.RawMessage(`{"type": "adaptive"}`)}}
		}
		return nil
	case hasSuffixAny(host, "aliyuncs.com", "qwencloud.com"):
		if off {
			return []kv{{"enable_thinking", jsonBool(false)}}
		}
		out := []kv{{"enable_thinking", jsonBool(true)}}
		if hasPrefixAny(slug, "qwen3.8", "qwen4") {
			out = append(out, kv{"reasoning_effort", e})
		}
		return out
	case strings.HasSuffix(host, "mistral.ai") || hasPrefixAny(slug, "mistral-large-4", "mistral-medium-26", "mistral-medium-3"):
		if strings.HasPrefix(slug, "mistral-large-4") {
			if off {
				return nil
			}
			return []kv{{"reasoning_effort", e}}
		}
		if hasPrefixAny(slug, "mistral-medium-26", "mistral-medium-3") {
			return []kv{{"reasoning_effort", noneOr()}}
		}
		return nil
	case strings.HasSuffix(host, "groq.com") && hasPrefixAny(slug, "gpt-oss", "qwen3"):
		if off {
			if strings.HasPrefix(slug, "qwen3") {
				return []kv{{"reasoning_effort", jsonString("none")}}
			}
			return nil
		}
		return []kv{{"reasoning_effort", e}}
	case strings.Contains(host, "generativelanguage.googleapis.com") || hasPrefixAny(slug, "gemini-2.5", "gemini-3", "gemini-4",
		"o1", "o3", "o4", "gpt-5", "gpt-6", "grok-3-mini", "grok-4", "qwen3", "qwen4"):
		if off && strings.Contains(host, "generativelanguage.googleapis.com") {
			return nil
		}
		return []kv{{"reasoning_effort", e}}
	}
	return nil
}

// mistralID maps a tool call id to the 9 alphanumeric characters Mistral accepts,
// consistently within one request.
func mistralID(raw string, mapping map[string]string) string {
	if v, ok := mapping[raw]; ok {
		return v
	}
	var clean []rune
	for _, c := range raw {
		if unicode.IsLetter(c) || unicode.IsDigit(c) {
			clean = append(clean, c)
		}
	}
	sum := sha256.Sum256([]byte(raw))
	digest := hex.EncodeToString(sum[:])
	var cand string
	if len(clean) >= 9 {
		cand = string(clean[:9])
	} else {
		cand = string([]rune(string(clean) + digest)[:9])
	}
	used := map[string]bool{}
	for _, v := range mapping {
		used[v] = true
	}
	for used[cand] {
		s := sha256.Sum256([]byte(cand + "x"))
		cand = hex.EncodeToString(s[:])[:9]
	}
	mapping[raw] = cand
	return cand
}

// idString is the string form of an id value (None and absent are "None" so that
// they map consistently, as any other value).
func idString(r gjson.Result) string {
	if !r.Exists() || r.Type == gjson.Null {
		return "None"
	}
	return r.String()
}

// validImageSource checks an Anthropic image source's schema (not its payload).
func validImageSource(src gjson.Result) bool {
	if !src.IsObject() {
		return false
	}
	switch src.Get("type").String() {
	case "url":
		u := src.Get("url")
		return u.Type == gjson.String && u.Str != ""
	case "base64":
		d := src.Get("data")
		return oneOf(src.Get("media_type").String(), "image/png", "image/jpeg", "image/gif", "image/webp") &&
			d.Type == gjson.String && d.Str != ""
	}
	return false
}

// normalizeImage repairs known image wrappers into an image_url part on the wire;
// the transcript keeps what the model wrote.
func normalizeImage(block gjson.Result) json.RawMessage {
	kind := block.Get("type").String()
	if !block.IsObject() || !oneOf(kind, "image_url", "input_image", "image") {
		return json.RawMessage(block.Raw)
	}
	raw := block.Get("image_url")
	if kind == "image_url" && raw.IsObject() && raw.Get("url").Type == gjson.String && raw.Get("url").Str != "" {
		return json.RawMessage(block.Raw)
	}
	cache := block.Get("cache_control")
	detail := block.Get("detail")
	var urlStr string
	have := false
	if kind == "image" {
		raw = gjson.Result{}
		src := block.Get("source")
		if validImageSource(src) {
			if src.Get("type").String() == "url" {
				urlStr, have = src.Get("url").String(), true
			} else {
				urlStr, have = "data:"+src.Get("media_type").String()+";base64,"+src.Get("data").String(), true
			}
		}
	}
	for !have && raw.IsObject() { // a whole image block pasted into its own image_url field
		if d := raw.Get("detail"); d.Exists() {
			detail = d
		}
		if u := raw.Get("url"); u.Type == gjson.String && u.Str != "" {
			urlStr, have = u.Str, true
			break
		}
		raw = raw.Get("image_url")
	}
	if !have && raw.Type == gjson.String && raw.Str != "" {
		urlStr, have = raw.Str, true
	}
	var o object
	if have && urlStr != "" {
		var u object
		u.set("url", jsonString(urlStr))
		if detail.Type == gjson.String && oneOf(detail.Str, "auto", "low", "high") {
			u.set("detail", json.RawMessage(detail.Raw))
		}
		o.set("type", jsonString("image_url"))
		o.set("image_url", u.bytes())
	} else {
		o.set("type", jsonString("text"))
		o.set("text", jsonString("[harness] image not sent: missing or invalid image URL or source."))
	}
	if cache.Exists() {
		o.set("cache_control", json.RawMessage(cache.Raw))
	}
	return o.bytes()
}

func normalizeImages(it json.RawMessage) json.RawMessage {
	c := gjson.GetBytes(it, "content")
	if !c.IsArray() {
		return it
	}
	var parts []json.RawMessage
	for _, b := range c.Array() {
		parts = append(parts, normalizeImage(b))
	}
	out, err := sjson.SetRawBytes(bytes.Clone(it), "content", rawArray(parts))
	if err != nil {
		return it
	}
	return out
}

// plainText is the text of "text" / "input_text" / "output_text" parts, or a
// string content as is.
func plainText(c gjson.Result) string {
	if c.Type == gjson.String {
		return c.Str
	}
	var b strings.Builder
	for _, p := range c.Array() {
		if p.IsObject() && oneOf(p.Get("type").String(), "text", "input_text", "output_text") {
			if t := p.Get("text"); truthy(t) {
				b.WriteString(t.String())
			}
		}
	}
	return b.String()
}

func setRaw(it json.RawMessage, key string, v json.RawMessage) json.RawMessage {
	out, err := sjson.SetRawBytes(bytes.Clone(it), gjsonKey(key), v)
	if err != nil {
		return it
	}
	return out
}

func delKey(it json.RawMessage, key string) json.RawMessage {
	out, err := sjson.DeleteBytes(bytes.Clone(it), gjsonKey(key))
	if err != nil {
		return it
	}
	return out
}

// markAnthropicCache puts cache_control breakpoints on the first and last messages
// (OpenRouter forwards them to anthropic/* models).
func markAnthropicCache(messages []json.RawMessage) []json.RawMessage {
	out := append([]json.RawMessage(nil), messages...)
	targets := []int{0}
	if len(out) > 1 {
		targets = append(targets, len(out)-1)
	}
	ephemeral := json.RawMessage(`{"type": "ephemeral"}`)
	for _, i := range targets {
		c := gjson.GetBytes(out[i], "content")
		switch {
		case c.Type == gjson.String && c.Str != "":
			var o object
			o.set("type", jsonString("text"))
			o.set("text", json.RawMessage(c.Raw))
			o.set("cache_control", ephemeral)
			out[i] = setRaw(out[i], "content", rawArray([]json.RawMessage{o.bytes()}))
		case c.IsArray():
			blocks := c.Array()
			if len(blocks) == 0 || !blocks[len(blocks)-1].IsObject() || blocks[len(blocks)-1].Get("cache_control").Exists() {
				continue
			}
			parts := make([]json.RawMessage, len(blocks))
			for j, b := range blocks {
				parts[j] = json.RawMessage(b.Raw)
			}
			parts[len(parts)-1] = setRaw(parts[len(parts)-1], "cache_control", ephemeral)
			out[i] = setRaw(out[i], "content", rawArray(parts))
		}
	}
	return out
}

// chatTools converts function tools ({"type":"function","name","description",
// "parameters"}) to Chat Completions tools.
func chatTools(specs []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(specs))
	for _, t := range specs {
		r := gjson.ParseBytes(t)
		var fn object
		fn.set("name", json.RawMessage(rawOrNull(r.Get("name"))))
		fn.set("description", json.RawMessage(rawOrNull(r.Get("description"))))
		fn.set("parameters", json.RawMessage(rawOrNull(r.Get("parameters"))))
		var o object
		o.set("type", jsonString("function"))
		o.set("function", fn.bytes())
		out = append(out, o.bytes())
	}
	return out
}

func rawOrNull(r gjson.Result) string {
	if !r.Exists() {
		return "null"
	}
	return r.Raw
}

// Body builds the request body.
func (p *ChatProvider) Body(req *Request) []byte {
	s := settings{req.Config}
	host, raw, slug := chatTarget(s.apiBase(), s.str("model"))
	setting := s.get("send_reasoning")
	if !setting.Exists() {
		setting = gjson.Parse(`"auto"`)
	}
	sendReasoning, fillEmpty := chatSendsReasoning(setting, host, slug, req.Items)
	mistral := strings.HasSuffix(host, "mistral.ai") || hasPrefixAny(slug, mistralModels...)
	ids := map[string]string{}
	var sys object
	sys.set("role", jsonString("system"))
	sys.set("content", jsonString(req.Prompt))
	messages := []json.RawMessage{sys.bytes()}
	lastRole := func() string { return gjson.GetBytes(messages[len(messages)-1], "role").String() }
	for _, it := range req.Items {
		it = normalizeImages(it)
		r := gjson.ParseBytes(it)
		role := r.Get("role").String()
		switch {
		case role == "assistant":
			m := bytes.Clone(it)
			if !sendReasoning {
				for _, k := range reasoningKeys {
					if gjson.GetBytes(m, k).Exists() {
						m = delKey(m, k)
					}
				}
			}
			mr := gjson.ParseBytes(m)
			hasReasoning := truthy(mr.Get("reasoning_content")) || truthy(mr.Get("reasoning")) || truthy(mr.Get("reasoning_details"))
			if !truthy(mr.Get("content")) && !truthy(mr.Get("tool_calls")) && !(sendReasoning && hasReasoning) {
				continue // nothing to send (a cut-off reply); most APIs reject it
			}
			if c := mr.Get("content"); !c.Exists() || c.Type == gjson.Null {
				m = setRaw(m, "content", json.RawMessage(`""`)) // gateways reject null assistant content
			}
			calls := mr.Get("tool_calls")
			if sendReasoning && fillEmpty && truthy(calls) && !mr.Get("reasoning_content").Exists() {
				prev := ""
				if v := mr.Get("reasoning"); truthy(v) {
					prev = v.String()
				}
				m = setRaw(m, "reasoning_content", jsonString(prev))
			}
			if mistral && truthy(calls) {
				var tcs []json.RawMessage
				for _, tc := range calls.Array() {
					tcs = append(tcs, setRaw(json.RawMessage(tc.Raw), "id", jsonString(mistralID(idString(tc.Get("id")), ids))))
				}
				m = setRaw(m, "tool_calls", rawArray(tcs))
			}
			messages = append(messages, m)
		case role == "tool" && mistral:
			messages = append(messages, setRaw(it, "tool_call_id", jsonString(mistralID(idString(r.Get("tool_call_id")), ids))))
		default:
			if mistral && role == "user" && lastRole() == "tool" {
				messages = append(messages, json.RawMessage(`{"role": "assistant", "content": "Done."}`))
			}
			if role == "tool" { // a gateway may want a string where the model wrote parts
				it = setRaw(it, "content", jsonString(plainText(r.Get("content"))))
			}
			messages = append(messages, it)
		}
	}
	if strings.Contains(host, "openrouter.ai") && (strings.Contains(raw, "anthropic/") || strings.HasPrefix(slug, "claude-")) {
		messages = markAnthropicCache(messages)
	}
	stream := s.boolDefault("stream", true)
	var o object
	o.set("model", jsonString(Deployment(s.str("model"), s.get("accounts"))))
	o.set("messages", rawArray(messages))
	o.set("tools", rawArray(chatTools(req.Tools)))
	o.set("stream", jsonBool(stream))
	p.mu.Lock()
	noOpts := p.noStreamOptions
	p.mu.Unlock()
	if stream && !noOpts {
		o.set("stream_options", json.RawMessage(`{"include_usage": true}`))
	}
	if m := s.get("max_output_tokens"); truthy(m) {
		key := "max_tokens"
		if hasPrefixAny(slug, "o1", "o3", "o4", "gpt-5", "gpt-6") {
			key = "max_completion_tokens"
		}
		o.set(key, jsonInt(m.Int()))
	}
	for _, f := range chatEffort(s.get("reasoning_effort"), host, slug) {
		o.set(f.k, f.v)
	}
	if lora := loraAdapter(req); lora != "" {
		o.set("lora_adapter", jsonString(lora))
	}
	if extra := s.get("request_extra"); extra.IsObject() { // explicit user fields always win
		extra.ForEach(func(k, v gjson.Result) bool {
			o.set(k.String(), json.RawMessage(v.Raw))
			return true
		})
	}
	return o.bytes()
}

// Headers are the request headers; OpenRouter gets x-session-id for affinity.
func (p *ChatProvider) Headers(req *Request, token string) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if strings.Contains((settings{req.Config}).host(), "openrouter.ai") {
		h.Set("x-session-id", uuidString(req.SessionID))
	}
	return h
}

// Call implements Provider.
func (p *ChatProvider) Call(ctx context.Context, req *Request, sink func(Event)) (*Response, error) {
	s := settings{req.Config}
	r := &retrier{req: req, s: s}
	return r.run(ctx, func(ctx context.Context, creds Credentials, st *attemptState) (*Response, error) {
		if s.apiBase() == "" {
			return nil, &HTTPError{Status: 400, Body: `{"error": {"message": "openai-chat needs api_base, e.g. https://openrouter.ai/api/v1"}}`}
		}
		t0 := time.Now()
		send := func(st *attemptState) (*Response, error) {
			body := p.Body(req)
			if req.Hooks.OnSend != nil {
				req.Hooks.OnSend(body, "messages")
			}
			x := &exchange{
				client: p.Client, url: strings.TrimRight(s.apiBase(), "/") + "/chat/completions",
				header: p.Headers(req, creds.Token), body: body, stream: gjson.GetBytes(body, "stream").Bool(),
				idle: s.idleTimeout(), userAgent: req.UserAgent,
				readStream: func(sr *SSEReader) (*Response, error) { return chatReadStream(sr, sink) },
				fromJSON:   chatFromJSON,
			}
			return x.post(ctx, st)
		}
		resp, err := send(st)
		resp, err = p.localEngine(ctx, r, req, st, send, resp, err)
		var he *HTTPError
		if errors.As(err, &he) && he.Status == 400 && strings.Contains(he.Body, "stream_options") {
			p.mu.Lock()
			retry := !p.noStreamOptions && s.boolDefault("stream", true)
			p.noStreamOptions = true
			p.mu.Unlock()
			if retry {
				st.started = false
				resp, err = send(st)
				resp, err = p.localEngine(ctx, r, req, st, send, resp, err)
			}
		}
		if resp != nil {
			resp.Transport = "http"
			resp.Latency = time.Since(t0)
		}
		return resp, err
	})
}

// DefaultKVRetryMax is how many times a 507 (KV cache exhausted) is retried
// when kv_retry_max is not set.
const DefaultKVRetryMax = 3

// loraAdapter is the adapter to request: the request's field, else the config.
func loraAdapter(req *Request) string {
	if req.LoraAdapter != "" {
		return req.LoraAdapter
	}
	return (settings{req.Config}).str("lora_adapter")
}

// localEngine handles the answers of a local inference engine: 507 is retried
// with backoff up to kv_retry_max times and then reported as a *ModelError
// matching ErrKVExhausted; 404 to a request naming a LoRA adapter is reported at
// once as a *ModelError matching ErrNoAdapter. Other outcomes pass through.
func (p *ChatProvider) localEngine(ctx context.Context, r *retrier, req *Request, st *attemptState,
	send func(*attemptState) (*Response, error), resp *Response, err error) (*Response, error) {
	limit := r.s.retryLimit("kv_retry_max", DefaultKVRetryMax)
	for n := 0; ; n++ {
		var he *HTTPError
		if !errors.As(err, &he) {
			return resp, err
		}
		switch {
		case he.Status == 404 && loraAdapter(req) != "":
			m := newModelError(404, fmt.Sprintf("the engine has no LoRA adapter %q (HTTP 404: %s)",
				loraAdapter(req), ErrorDetail(he.Body)))
			m.kind = ErrNoAdapter
			return nil, m
		case he.Status != 507:
			return resp, err
		}
		if n >= limit {
			m := newModelError(507, he.Body)
			m.kind, m.RetriedFor = ErrKVExhausted, r.waited
			return nil, m
		}
		d := r.delay(n)
		if he.RetryAfter != nil {
			d = *he.RetryAfter
		}
		ok, serr := r.backoff(ctx, RetryInfo{Reason: "HTTP 507", Status: 507, Wait: d, Attempt: n,
			Detail: ErrorDetail(he.Body), Layer: "request", MaxRetries: limit})
		if serr != nil {
			return nil, serr
		}
		if !ok {
			m := newModelError(507, he.Body)
			m.kind, m.RetriedFor = ErrKVExhausted, r.waited
			return nil, m
		}
		r.failed(err)
		st.started = false
		resp, err = send(st)
	}
}

// chatUsage converts Chat Completions usage to the Responses shape.
func chatUsage(u gjson.Result) Usage {
	cached := u.Get("prompt_tokens_details.cached_tokens").Int()
	if cached == 0 {
		cached = u.Get("prompt_cache_hit_tokens").Int()
	}
	out := Usage{
		InputTokens:      u.Get("prompt_tokens").Int(),
		CachedTokens:     cached,
		CacheWriteTokens: u.Get("prompt_tokens_details.cache_write_tokens").Int(),
		OutputTokens:     u.Get("completion_tokens").Int(),
		ReasoningTokens:  u.Get("completion_tokens_details.reasoning_tokens").Int(),
	}
	if c := u.Get("cost"); c.Type == gjson.Number {
		v := c.Float()
		out.CostUSD = &v
	}
	return out
}

func chatStatus(finish string) (string, json.RawMessage) {
	if finish == "length" {
		return "incomplete", json.RawMessage(`{"reason": "length"}`)
	}
	return "completed", nil
}

// chatFromJSON reads a non-streamed reply, which must be a finished one.
func chatFromJSON(data []byte) (*Response, error) {
	obj, err := checkJSONReply(data, func(d json.RawMessage) bool {
		c := gjson.GetBytes(d, "choices")
		if !truthy(c) {
			return false
		}
		first := c.Array()[0]
		f := first.Get("finish_reason")
		return first.Get("message").IsObject() && f.Exists() && f.Type != gjson.Null
	})
	if err != nil {
		return nil, err
	}
	r := gjson.ParseBytes(obj)
	choice := r.Get("choices.0")
	msg := choice.Get("message")
	var o object
	o.set("role", jsonString("assistant"))
	content := json.RawMessage(`""`)
	if c := msg.Get("content"); truthy(c) {
		content = json.RawMessage(c.Raw)
	}
	o.set("content", content)
	if tc := msg.Get("tool_calls"); truthy(tc) {
		raw := json.RawMessage(tc.Raw)
		for n, c := range tc.Array() { // a call without an id is named as in a stream
			if !truthy(c.Get("id")) {
				if b, err := sjson.SetBytes(bytes.Clone(raw), strconv.Itoa(n)+".id", "call_"+strconv.Itoa(n)); err == nil {
					raw = b
				}
			}
		}
		o.set("tool_calls", raw)
	}
	if rc := msg.Get("reasoning_content"); truthy(rc) {
		o.set("reasoning_content", json.RawMessage(rc.Raw))
	} else if rc := msg.Get("reasoning"); truthy(rc) {
		o.set("reasoning_content", json.RawMessage(rc.Raw))
	}
	if rd := msg.Get("reasoning_details"); truthy(rd) {
		o.set("reasoning_details", json.RawMessage(rd.Raw))
	}
	finish := choice.Get("finish_reason").String()
	status, inc := chatStatus(finish)
	resp := &Response{Output: o.bytes(), Usage: chatUsage(r.Get("usage")), Model: r.Get("model").String(),
		Status: status, Incomplete: inc}
	if truthy(msg.Get("refusal")) || finish == "content_filter" {
		resp.Refusal = json.RawMessage(`{"type": "refusal"}`)
	}
	return resp, nil
}

// chatCall accumulates one streamed tool call.
type chatCall struct {
	id     gjson.Result
	name   strings.Builder
	args   strings.Builder
	extras object
}

// chatReadStream assembles a streamed reply into an assistant message and reports
// Responses-style events to sink.
func chatReadStream(sr *SSEReader, sink func(Event)) (*Response, error) {
	emit := func(kind string, data string) {
		if sink != nil {
			sink(Event{Kind: kind, Data: json.RawMessage(data)})
		}
	}
	var (
		content, reasoning strings.Builder
		model, finish      string
		details            []json.RawMessage
		calls              = map[int]*chatCall{}
		usage              gjson.Result
		done, started      bool
		refused            bool
	)
	for {
		_, data, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(data) == "[DONE]" {
			done = true
			break
		}
		if !gjson.Valid(data) {
			continue
		}
		chunk := gjson.Parse(data)
		if e := chunk.Get("error"); truthy(e) {
			errObj := e.Raw
			if !e.IsObject() {
				var o object
				o.set("message", jsonString(e.String()))
				errObj = string(o.bytes())
			}
			eo := gjson.Parse(errObj)
			code := eo.Get("code").String()
			if !truthy(eo.Get("code")) {
				code = eo.Get("type").String()
			}
			return nil, newStreamFailure(code, `{"error": `+errObj+`}`)
		}
		if m := chunk.Get("model"); truthy(m) {
			model = m.String()
		}
		if u := chunk.Get("usage"); truthy(u) {
			usage = u
		}
		for _, choice := range chunk.Get("choices").Array() {
			delta := choice.Get("delta")
			refused = refused || truthy(delta.Get("refusal"))
			if rd := delta.Get("reasoning_details"); truthy(rd) {
				details = mergeStreamList(details, rd)
			}
			piece := delta.Get("reasoning_content")
			if !truthy(piece) {
				piece = delta.Get("reasoning")
			}
			if truthy(piece) && piece.Type == gjson.String {
				if !started {
					started = true
					emit("response.reasoning_summary_part.added", "{}")
				}
				reasoning.WriteString(piece.Str)
				emit("response.reasoning_summary_text.delta", `{"delta": `+string(jsonString(piece.Str))+`}`)
			}
			if c := delta.Get("content"); truthy(c) {
				content.WriteString(c.String())
				emit("response.output_text.delta", `{"delta": `+string(jsonString(c.String()))+`}`)
			}
			for _, tc := range delta.Get("tool_calls").Array() {
				idx := len(calls)
				if i := tc.Get("index"); i.Exists() && i.Type != gjson.Null {
					idx = int(i.Int())
				}
				slot := calls[idx]
				if slot == nil {
					slot = &chatCall{}
					calls[idx] = slot
				}
				if id := tc.Get("id"); truthy(id) {
					slot.id = id
				}
				slot.name.WriteString(tc.Get("function.name").String())
				slot.args.WriteString(tc.Get("function.arguments").String())
				tc.ForEach(func(k, v gjson.Result) bool { // vendor fields, e.g. a thought signature
					key := k.String()
					if oneOf(key, "index", "id", "type", "function") || v.Type == gjson.Null {
						return true
					}
					slot.extras.set(key, mergeObjects(slot.extras.get(key), v))
					return true
				})
			}
			if f := choice.Get("finish_reason"); truthy(f) {
				finish = f.String()
			}
		}
	}
	if !done && finish == "" {
		return nil, streamInterrupted("the stream ended before its final chunk")
	}
	if !done && !usage.Exists() { // the usage comes after the finishing chunk
		return nil, streamInterrupted("the stream ended before its usage")
	}
	if started {
		emit("response.reasoning_summary_part.done", "{}")
	}
	emit("response.output_item.done", "{}")
	emit("response.completed", "{}")
	var msg object
	msg.set("role", jsonString("assistant"))
	switch {
	case content.Len() > 0:
		msg.set("content", jsonString(content.String()))
	case len(calls) > 0:
		msg.set("content", json.RawMessage(`""`))
	default:
		msg.set("content", json.RawMessage("null"))
	}
	if len(calls) > 0 {
		keys := make([]int, 0, len(calls))
		for k := range calls {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		var list []json.RawMessage
		for n, k := range keys {
			c := calls[k]
			var o object
			if c.id.Exists() {
				o.set("id", json.RawMessage(c.id.Raw))
			} else {
				o.set("id", jsonString("call_"+strconv.Itoa(n)))
			}
			o.set("type", jsonString("function"))
			var fn object
			fn.set("name", jsonString(c.name.String()))
			fn.set("arguments", jsonString(c.args.String()))
			o.set("function", fn.bytes())
			for i, k := range c.extras.keys {
				o.set(k, c.extras.vals[i])
			}
			list = append(list, o.bytes())
		}
		msg.set("tool_calls", rawArray(list))
	}
	if reasoning.Len() > 0 {
		msg.set("reasoning_content", jsonString(reasoning.String()))
	}
	if len(details) > 0 {
		msg.set("reasoning_details", rawArray(details))
	}
	status, inc := chatStatus(finish)
	resp := &Response{Output: msg.bytes(), Usage: chatUsage(usage), Model: model, Status: status, Incomplete: inc}
	if refused || finish == "content_filter" {
		resp.Refusal = json.RawMessage(`{"type": "refusal"}`)
	}
	return resp, nil
}

func (o *object) get(k string) json.RawMessage {
	for i, key := range o.keys {
		if key == k {
			return o.vals[i]
		}
	}
	return nil
}

// mergeObjects: v, or prev updated with v's keys when both are objects.
func mergeObjects(prev json.RawMessage, v gjson.Result) json.RawMessage {
	if prev == nil || !v.IsObject() || !gjson.ParseBytes(prev).IsObject() {
		return json.RawMessage(v.Raw)
	}
	out := bytes.Clone(prev)
	v.ForEach(func(k, val gjson.Result) bool {
		out = setRaw(out, k.String(), json.RawMessage(val.Raw))
		return true
	})
	return out
}

// mergeStreamList accumulates streamed indexed objects (such as OpenRouter
// reasoning_details): a piece with the index and type of an earlier one extends
// its text/summary/data/signature and overwrites other fields.
func mergeStreamList(acc []json.RawMessage, incoming gjson.Result) []json.RawMessage {
	if !incoming.IsArray() {
		return acc
	}
	for _, item := range incoming.Array() {
		if !item.IsObject() {
			continue
		}
		idx := item.Get("index")
		i := int(idx.Int())
		if idx.Type == gjson.Number && float64(i) == idx.Num && i >= 0 && i < len(acc) &&
			gjson.GetBytes(acc[i], "type").Raw == item.Get("type").Raw {
			cur := acc[i]
			item.ForEach(func(k, v gjson.Result) bool {
				key := k.String()
				switch {
				case oneOf(key, "text", "summary", "data", "signature") && v.Type == gjson.String:
					prev := gjson.GetBytes(cur, gjsonKey(key))
					s := ""
					if truthy(prev) {
						s = prev.String()
					}
					cur = setRaw(cur, key, jsonString(s+v.Str))
				case v.Type != gjson.Null:
					cur = setRaw(cur, key, json.RawMessage(v.Raw))
				}
				return true
			})
			acc[i] = cur
		} else {
			acc = append(acc, json.RawMessage(item.Raw))
		}
	}
	return acc
}

// Digest implements Provider.
func (p *ChatProvider) Digest(resp *Response, keepReasoning bool) ([]json.RawMessage, []ToolCall, string) {
	msg := resp.Output
	if !gjson.ParseBytes(msg).IsObject() {
		msg = json.RawMessage(`{"role": "assistant", "content": ""}`)
	}
	msg = bytes.Clone(msg)
	if !keepReasoning {
		for _, k := range reasoningKeys {
			if gjson.GetBytes(msg, k).Exists() {
				msg = delKey(msg, k)
			}
		}
	}
	r := gjson.ParseBytes(msg)
	var calls []ToolCall
	for _, c := range r.Get("tool_calls").Array() {
		args := c.Get("function.arguments").String()
		if !truthy(c.Get("function.arguments")) {
			args = "{}"
		}
		calls = append(calls, ToolCall{CallID: c.Get("id").String(), Name: c.Get("function.name").String(), Arguments: args})
	}
	return []json.RawMessage{msg}, calls, partsText(r.Get("content"))
}
