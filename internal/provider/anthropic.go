package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Anthropic Messages API constants.
const (
	AnthropicAPIBase = "https://api.anthropic.com"
	AnthropicKeyEnv  = "ANTHROPIC_API_KEY"
	AnthropicVersion = "2023-06-01"        // anthropic-version header
	VertexVersion    = "vertex-2023-10-16" // anthropic_version body field on Vertex AI
	// AnthropicMaxTokens is max_tokens when max_output_tokens is unset (the model's maximum).
	AnthropicMaxTokens = 128000
	// anthropicOldMaxTokens applies to models without adaptive thinking.
	anthropicOldMaxTokens = 64000
	// CacheBreakpoints is the API's limit of cache breakpoints per request, the
	// top-level automatic one included.
	CacheBreakpoints = 4
	// cacheEnds is how many earlier request ends are remembered for breakpoints.
	cacheEnds = 3
)

var (
	// systemModels take mid-conversation system messages; other models get them as
	// user text.
	systemModels = []string{"claude-opus-5-5", "claude-opus-5", "claude-opus-4-8", "claude-sonnet-5-5", "claude-haiku-5-5",
		"claude-fable-5-2", "claude-fable-5-1", "claude-fable-5", "claude-mythos"}
	systemModelRe = regexp.MustCompile(`^claude-(?:opus|sonnet|haiku|fable)-(?:[6-9]|\d{2,})`)
	// noAdaptiveThinking models take neither adaptive thinking nor an effort.
	noAdaptiveThinking = []string{"claude-haiku-4-5", "claude-sonnet-4-5", "claude-opus-4-5", "claude-opus-4-1",
		"claude-opus-4-0", "claude-sonnet-4-0", "claude-3"}
	vertexRe = regexp.MustCompile(`^(https?://[^/]+/v1)/projects/([^/]+)/locations/([^/]+)/?$`)
)

// ClaudeName is the Claude model name inside a gateway's name
// (my-gateway-claude-opus-5-5 -> claude-opus-5-5).
func ClaudeName(model string) string {
	if i := strings.Index(model, "claude-"); i >= 0 {
		return model[i:]
	}
	return model
}

// TakesSystem reports whether the model accepts system messages mid-conversation.
func TakesSystem(model string) bool {
	name := strings.ToLower(ClaudeName(model))
	return hasPrefixAny(name, systemModels...) || systemModelRe.MatchString(name)
}

// VertexTarget splits a Vertex AI location address
// (https://aiplatform.googleapis.com/v1/projects/<project>/locations/<location>)
// into its API root, project and location.
func VertexTarget(apiBase string) (root, project, location string, ok bool) {
	m := vertexRe.FindStringSubmatch(apiBase)
	if m == nil {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// AnthropicProvider speaks the Anthropic Messages API, directly or through Vertex
// AI (config auth "google" with a Vertex location as api_base). The transcript is
// the "messages" list; assistant turns are kept exactly as returned, thinking
// blocks and signatures included.
//
// A provider remembers where its last three successful requests ended: each gets
// a prompt-cache breakpoint in the next request, so an edit near the end of the
// transcript still finds an earlier cache entry. Call ResetCachePoints when the
// history is replaced (compaction).
type AnthropicProvider struct {
	Client *http.Client // nil: DefaultClient

	mu   sync.Mutex
	ends []int // message counts of the last requests
}

// NewAnthropic returns the Anthropic Messages provider.
func NewAnthropic() *AnthropicProvider { return &AnthropicProvider{} }

// Format implements Provider.
func (p *AnthropicProvider) Format() string { return Anthropic }

// Steer implements Provider: Messages API calls cannot be steered.
func (p *AnthropicProvider) Steer(context.Context, string) error { return ErrUnsupported }

// ResetCachePoints forgets the earlier request ends.
func (p *AnthropicProvider) ResetCachePoints() {
	p.mu.Lock()
	p.ends = nil
	p.mu.Unlock()
}

func (p *AnthropicProvider) requestEnds() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.ends...)
}

func (p *AnthropicProvider) addEnd(n int) {
	p.mu.Lock()
	p.ends = append(p.ends, n)
	if len(p.ends) > cacheEnds {
		p.ends = append([]int(nil), p.ends[len(p.ends)-cacheEnds:]...)
	}
	p.mu.Unlock()
}

// anthropicSendable drops what the API rejects and the transcript keeps: a
// thinking block without its signature (a reply cut off mid-thinking), redacted
// thinking without data, an empty text block, and a message left with no content.
func anthropicSendable(items []json.RawMessage) []json.RawMessage {
	ok := func(b gjson.Result) bool {
		if !b.IsObject() {
			return true
		}
		switch b.Get("type").String() {
		case "thinking":
			return truthy(b.Get("signature"))
		case "redacted_thinking":
			return truthy(b.Get("data"))
		case "text":
			return truthy(b.Get("text"))
		}
		return true
	}
	out := make([]json.RawMessage, 0, len(items))
	for _, m := range items {
		c := gjson.GetBytes(m, "content")
		if c.IsArray() {
			all := c.Array()
			var kept []json.RawMessage
			for _, b := range all {
				if ok(b) {
					kept = append(kept, json.RawMessage(b.Raw))
				}
			}
			if len(kept) == 0 {
				continue
			}
			if len(kept) != len(all) {
				m = setRaw(m, "content", rawArray(kept))
			}
		} else if !truthy(c) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// imageMime is the supported image type sniffed from the leading bytes, or "".
func imageMime(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "image/gif"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// quoted shows a path the way the error texts quote it.
func quoted(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

// materializeImage turns an image block whose source is missing or invalid but
// that names a local file ("path") into a base64 image on the wire; a file that
// cannot be sent becomes a text block saying why. A valid source is sent as is.
func materializeImage(block gjson.Result, workdir string) json.RawMessage {
	if validImageSource(block.Get("source")) {
		return json.RawMessage(block.Raw)
	}
	cache := block.Get("cache_control")
	unavailable := func(reason string) json.RawMessage {
		var o object
		o.set("type", jsonString("text"))
		o.set("text", jsonString("[harness] image not sent: "+reason))
		if cache.Exists() {
			o.set("cache_control", json.RawMessage(cache.Raw))
		}
		return o.bytes()
	}
	raw := block.Get("path")
	if raw.Type != gjson.String || raw.Str == "" {
		return unavailable("missing or invalid source and no local image path.")
	}
	name := raw.Str
	if strings.ContainsRune(name, 0) {
		return unavailable("local image path contains a NUL byte.")
	}
	path := name
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(h, path[1:])
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(workdir, path)
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() { // pipes and devices could block the call
		return unavailable(quoted(name) + " does not exist or is not a regular file.")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return unavailable("could not read " + quoted(name) + ": " + err.Error())
	}
	mime := imageMime(data[:min(12, len(data))])
	if mime == "" {
		return unavailable(quoted(name) + " is not a supported PNG, JPEG, GIF or WEBP image.")
	}
	var src object
	src.set("type", jsonString("base64"))
	src.set("media_type", jsonString(mime))
	src.set("data", jsonString(base64.StdEncoding.EncodeToString(data)))
	var o object
	o.set("type", jsonString("image"))
	o.set("source", src.bytes())
	if cache.Exists() {
		o.set("cache_control", json.RawMessage(cache.Raw))
	}
	return o.bytes()
}

// materializeImages resolves local image blocks (also inside tool results) on the
// wire only, so a bad attachment cannot poison later turns.
func materializeImages(items []json.RawMessage, workdir string) []json.RawMessage {
	var content func(blocks []gjson.Result) (json.RawMessage, bool)
	content = func(blocks []gjson.Result) (json.RawMessage, bool) {
		parts := make([]json.RawMessage, len(blocks))
		changed := false
		for i, b := range blocks {
			parts[i] = json.RawMessage(b.Raw)
			if !b.IsObject() {
				continue
			}
			switch b.Get("type").String() {
			case "image":
				if !validImageSource(b.Get("source")) {
					parts[i], changed = materializeImage(b, workdir), true
				}
			case "tool_result":
				if c := b.Get("content"); c.IsArray() {
					if inner, ch := content(c.Array()); ch {
						parts[i], changed = setRaw(parts[i], "content", inner), true
					}
				}
			}
		}
		return rawArray(parts), changed
	}
	out := make([]json.RawMessage, len(items))
	for i, m := range items {
		out[i] = m
		if c := gjson.GetBytes(m, "content"); c.IsArray() {
			if v, ch := content(c.Array()); ch {
				out[i] = setRaw(m, "content", v)
			}
		}
	}
	return out
}

// cacheable: a message whose last block can carry a breakpoint.
func cacheable(m gjson.Result) bool {
	c := m.Get("content")
	role := m.Get("role").String()
	if (role != "user" && role != "assistant") || !c.IsArray() {
		return false
	}
	blocks := c.Array()
	if len(blocks) == 0 {
		return false
	}
	last := blocks[len(blocks)-1]
	kind := last.Get("type").String()
	return last.IsObject() && kind != "thinking" && kind != "redacted_thinking" &&
		!(kind == "text" && !truthy(last.Get("text"))) && !last.Get("cache_control").Exists()
}

// CachePoints are the messages that get an explicit prompt-cache breakpoint: where
// each of the earlier requests (ends: their message counts) ended, moved back to
// the nearest message that can carry one. The final message is left to the
// top-level automatic breakpoint, and breakpoints already in the transcript count
// against the API's limit.
func CachePoints(ends []int, messages []json.RawMessage) []int {
	parsed := make([]gjson.Result, len(messages))
	used := 0
	for i, m := range messages {
		parsed[i] = gjson.ParseBytes(m)
		if c := parsed[i].Get("content"); c.IsArray() {
			for _, b := range c.Array() {
				if b.IsObject() && b.Get("cache_control").Exists() {
					used++
				}
			}
		}
	}
	uniq := map[int]bool{}
	var sorted []int
	for _, e := range ends {
		if !uniq[e] {
			uniq[e] = true
			sorted = append(sorted, e)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sorted)))
	var points []int
	for _, end := range sorted {
		if len(points) >= CacheBreakpoints-1-used {
			break
		}
		i := min(end-1, len(messages)-2)
		for i >= 0 && !cacheable(parsed[i]) {
			i--
		}
		if i >= 0 && !containsInt(points, i) {
			points = append(points, i)
		}
	}
	sort.Ints(points)
	return points
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// markCachePoints puts a breakpoint on the last content block of each message in
// points; the messages passed in are not changed.
func markCachePoints(messages []json.RawMessage, points []int) []json.RawMessage {
	if len(points) == 0 {
		return messages
	}
	out := append([]json.RawMessage(nil), messages...)
	for _, i := range points {
		blocks := gjson.GetBytes(out[i], "content").Array()
		parts := make([]json.RawMessage, len(blocks))
		for j, b := range blocks {
			parts[j] = json.RawMessage(b.Raw)
		}
		parts[len(parts)-1] = setRaw(parts[len(parts)-1], "cache_control", json.RawMessage(`{"type": "ephemeral"}`))
		out[i] = setRaw(out[i], "content", rawArray(parts))
	}
	return out
}

// anthropicTools converts function tools to Messages API tools. Tool inputs
// stream as they are generated (eager_input_streaming); they are validated
// before running.
func anthropicTools(specs []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(specs))
	for _, t := range specs {
		r := gjson.ParseBytes(t)
		var o object
		o.set("name", json.RawMessage(rawOrNull(r.Get("name"))))
		o.set("description", json.RawMessage(rawOrNull(r.Get("description"))))
		o.set("input_schema", json.RawMessage(rawOrNull(r.Get("parameters"))))
		o.set("eager_input_streaming", jsonBool(true))
		out = append(out, o.bytes())
	}
	return out
}

// anthropicMessages is what of the transcript goes out, before cache breakpoints.
// A system message must precede an assistant message or end the list; one that
// does not, and every one on a model that takes none, goes as user text.
func anthropicMessages(req *Request) []json.RawMessage {
	s := settings{req.Config}
	workdir := s.str("workdir")
	if !truthy(s.get("workdir")) {
		workdir = "/app"
	}
	messages := materializeImages(anthropicSendable(req.Items), workdir)
	system := TakesSystem(s.str("model"))
	for i, m := range messages {
		if gjson.GetBytes(m, "role").String() != "system" {
			continue
		}
		keep := system && (i+1 == len(messages) || gjson.GetBytes(messages[i+1], "role").String() == "assistant")
		if !keep {
			messages[i] = setRaw(m, "role", jsonString("user"))
		}
	}
	return messages
}

// anthropicTarget is the request URL; vertex reports a Vertex AI address.
func anthropicTarget(s settings, model string) (target string, vertex bool, err error) {
	base := s.apiBase()
	if !truthy(s.get("api_base")) {
		base = AnthropicAPIBase
	}
	if s.str("auth") == "google" {
		root, project, location, ok := VertexTarget(base)
		if !ok {
			return "", false, errors.New(base + " is not a Vertex AI address like " +
				"https://aiplatform.googleapis.com/v1/projects/<project>/locations/global")
		}
		return root + "/projects/" + project + "/locations/" + location + "/publishers/anthropic/models/" + model +
			":streamRawPredict", true, nil
	}
	return strings.TrimRight(base, "/") + "/v1/messages?beta=true", false, nil
}

// Body builds the request body with cache breakpoints at the given earlier
// request ends; n is the number of messages sent.
func (p *AnthropicProvider) Body(req *Request, ends []int) (body []byte, n int) {
	s := settings{req.Config}
	model := s.str("model")
	old := hasPrefixAny(ClaudeName(model), noAdaptiveThinking...)
	maxTokens := int64(AnthropicMaxTokens)
	if old {
		maxTokens = anthropicOldMaxTokens
	}
	if m := s.get("max_output_tokens"); truthy(m) {
		maxTokens = m.Int()
	}
	messages := anthropicMessages(req)
	wire := markCachePoints(messages, CachePoints(ends, messages))
	_, vertex, _ := anthropicTarget(s, model)

	var o object
	o.set("max_tokens", jsonInt(maxTokens))
	o.set("messages", rawArray(wire))
	if !vertex { // Vertex AI takes the model in the URL
		o.set("model", jsonString(Deployment(model, s.get("accounts"))))
	}
	o.set("cache_control", json.RawMessage(`{"type": "ephemeral"}`))
	effort := "medium"
	if e := s.get("reasoning_effort"); truthy(e) {
		effort = e.String()
		if e.Type == gjson.True {
			effort = "True"
		}
	}
	var thinking json.RawMessage
	switch {
	case old:
	case effort == "none" || effort == "off": // Claude has no "none" effort: thinking is turned off instead
		thinking = thinkingDisabled
	default:
		var t object
		t.set("type", jsonString("adaptive"))
		if truthy(s.get("reasoning_summary")) {
			t.set("display", jsonString("summarized"))
		}
		thinking = t.bytes()
		var oc object
		oc.set("effort", jsonString(effort))
		o.set("output_config", oc.bytes())
	}
	o.set("system", jsonString(req.Prompt))
	if thinking != nil {
		o.set("thinking", thinking)
	}
	o.set("tools", rawArray(anthropicTools(req.Tools)))
	if !s.boolDefault("parallel_tool_calls", true) {
		o.set("tool_choice", json.RawMessage(`{"type": "auto", "disable_parallel_tool_use": true}`))
	}
	o.set("stream", jsonBool(true))
	if vertex {
		o.set("anthropic_version", jsonString(VertexVersion))
	}
	return o.bytes(), len(messages)
}

// Headers are the request headers: an API key goes as x-api-key with
// anthropic-version, a Google token (Vertex AI) as a bearer token.
func (p *AnthropicProvider) Headers(token string, vertex bool) http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	if vertex {
		h.Set("Authorization", "Bearer "+token)
	} else {
		h.Set("X-Api-Key", token)
		h.Set("Anthropic-Version", AnthropicVersion)
	}
	return h
}

func anthropicErrorBody(kind, msg string) string {
	var e object
	if kind != "" {
		e.set("type", jsonString(kind))
	}
	e.set("message", jsonString(msg))
	var o object
	o.set("error", e.bytes())
	return string(o.bytes())
}

// Call implements Provider. Every request streams; all retries are the retry
// loop's own.
func (p *AnthropicProvider) Call(ctx context.Context, req *Request, sink func(Event)) (*Response, error) {
	s := settings{req.Config}
	r := &retrier{req: req, s: s}
	return r.run(ctx, func(ctx context.Context, creds Credentials, st *attemptState) (*Response, error) {
		if creds.Token == "" {
			env := s.str("api_key_env")
			if env == "" {
				env = AnthropicKeyEnv
			}
			return nil, &HTTPError{Status: 401, Body: anthropicErrorBody("authentication_error", "set "+env)}
		}
		model := Deployment(s.str("model"), s.get("accounts"))
		target, vertex, err := anthropicTarget(s, model)
		if err != nil {
			return nil, &HTTPError{Status: 400, Body: anthropicErrorBody("", err.Error())}
		}
		body, n := p.Body(req, p.requestEnds())
		if req.Hooks.OnSend != nil {
			req.Hooks.OnSend(body, "messages")
		}
		t0 := time.Now()
		x := &exchange{
			client: p.Client, url: target, header: p.Headers(creds.Token, vertex), body: body, stream: true,
			idle: s.idleTimeout(), userAgent: req.UserAgent,
			readStream: func(sr *SSEReader) (*Response, error) { return anthropicReadStream(sr, sink) },
			fromJSON:   anthropicFromJSON,
		}
		resp, err := x.post(ctx, st)
		if err != nil {
			return nil, err
		}
		p.addEnd(n)
		resp.Transport = "http"
		resp.Latency = time.Since(t0)
		return resp, nil
	})
}

// blockFields is the field order of each content block type as the transcript
// keeps it; other fields follow in the order they arrived.
var blockFields = map[string][]string{
	"text":                                   {"citations", "text", "type"},
	"thinking":                               {"signature", "thinking", "type"},
	"redacted_thinking":                      {"data", "type"},
	"tool_use":                               {"id", "input", "name", "type", "caller", "toolset_name"},
	"server_tool_use":                        {"id", "input", "name", "type", "caller"},
	"web_search_tool_result":                 {"content", "tool_use_id", "type", "caller"},
	"web_fetch_tool_result":                  {"content", "tool_use_id", "type", "caller"},
	"advisor_tool_result":                    {"content", "tool_use_id", "type"},
	"code_execution_tool_result":             {"content", "tool_use_id", "type"},
	"bash_code_execution_tool_result":        {"content", "tool_use_id", "type"},
	"text_editor_code_execution_tool_result": {"content", "tool_use_id", "type"},
	"tool_search_tool_result":                {"content", "tool_use_id", "type"},
	"mcp_tool_use":                           {"id", "input", "name", "server_name", "type"},
	"mcp_tool_result":                        {"content", "is_error", "tool_use_id", "type"},
	"container_upload":                       {"file_id", "type"},
	"compaction":                             {"content", "encrypted_content", "type", "signature", "tool_changes"},
	"fallback":                               {"from", "to", "trigger", "type"},
	"mcp_tool_listing":                       {"mcp_server_name", "tools", "type"},
}

// cleanBlock lays a content block out in its type's field order and drops null
// fields.
func cleanBlock(b gjson.Result) json.RawMessage {
	if !b.IsObject() {
		return json.RawMessage(b.Raw)
	}
	var o object
	for _, k := range blockFields[b.Get("type").String()] {
		if v := b.Get(gjsonKey(k)); v.Exists() && v.Type != gjson.Null {
			o.set(k, json.RawMessage(v.Raw))
		}
	}
	b.ForEach(func(k, v gjson.Result) bool {
		if v.Type != gjson.Null && o.get(k.String()) == nil {
			o.set(k.String(), json.RawMessage(v.Raw))
		}
		return true
	})
	return o.bytes()
}

// partialJSON is a tool input that may have been cut off: the longest prefix that
// closes into valid JSON (an unfinished string or key is dropped), or {}.
func partialJSON(buf []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(buf)
	if json.Valid(trimmed) {
		return json.RawMessage(trimmed)
	}
	type cut struct {
		pos     int
		closers string
	}
	var (
		cuts       []cut
		stack      []byte
		inStr, esc bool
	)
	closersOf := func() string {
		s := make([]byte, len(stack))
		for i := range stack {
			s[i] = stack[len(stack)-1-i]
		}
		return string(s)
	}
	for i, c := range trimmed {
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
				cuts = append(cuts, cut{i + 1, closersOf()})
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			stack = append(stack, '}')
			cuts = append(cuts, cut{i + 1, closersOf()})
		case '[':
			stack = append(stack, ']')
			cuts = append(cuts, cut{i + 1, closersOf()})
		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			cuts = append(cuts, cut{i + 1, closersOf()})
		case ',':
			cuts = append(cuts, cut{i, closersOf()})
		}
	}
	if !inStr {
		cuts = append(cuts, cut{len(trimmed), closersOf()})
	}
	for i := len(cuts) - 1; i >= 0; i-- {
		cand := append(append([]byte(nil), trimmed[:cuts[i].pos]...), cuts[i].closers...)
		if json.Valid(cand) && bytes.HasPrefix(bytes.TrimSpace(cand), []byte("{")) {
			return cand
		}
	}
	return json.RawMessage("{}")
}

// streamBlock accumulates one streamed content block.
type streamBlock struct {
	start      gjson.Result // the content_block of content_block_start
	kind       string
	text       strings.Builder
	thinking   strings.Builder
	textDelta  bool
	thinkDelta bool
	signature  *string
	input      []byte
	citations  []json.RawMessage
	compaction map[string]json.RawMessage
}

func (b *streamBlock) final() json.RawMessage {
	out := json.RawMessage(b.start.Raw)
	if b.textDelta {
		out = setRaw(out, "text", jsonString(b.start.Get("text").String()+b.text.String()))
	}
	if b.thinkDelta {
		out = setRaw(out, "thinking", jsonString(b.start.Get("thinking").String()+b.thinking.String()))
	}
	if b.signature != nil {
		out = setRaw(out, "signature", jsonString(*b.signature))
	}
	if len(b.input) > 0 {
		out = setRaw(out, "input", partialJSON(b.input))
	}
	if len(b.citations) > 0 {
		var all []json.RawMessage
		for _, c := range b.start.Get("citations").Array() {
			all = append(all, json.RawMessage(c.Raw))
		}
		out = setRaw(out, "citations", rawArray(append(all, b.citations...)))
	}
	for _, k := range []string{"content", "encrypted_content"} {
		if v, ok := b.compaction[k]; ok {
			out = setRaw(out, k, v)
		}
	}
	return cleanBlock(gjson.ParseBytes(out))
}

// anthropicMessage is the assembled reply.
type anthropicMessage struct {
	start         gjson.Result // message_start's message
	model         string
	blocks        []json.RawMessage
	stopReason    gjson.Result
	stopSequence  gjson.Result
	stopDetails   gjson.Result
	usage         map[string]int64
	transforms    gjson.Result
	container     gjson.Result
	contextManage gjson.Result
}

func (m *anthropicMessage) response() *Response {
	stop := m.stopReason.String()
	resp := &Response{Output: rawArray(m.blocks), Model: m.model, Status: "completed"}
	if stop == "max_tokens" || stop == "model_context_window_exceeded" {
		resp.Status = "incomplete"
	}
	if stop == "max_tokens" || stop == "refusal" || stop == "model_context_window_exceeded" {
		var d object
		d.set("reason", jsonString(stop))
		if truthy(m.stopDetails) {
			d.set("stop_details", json.RawMessage(m.stopDetails.Raw))
		}
		resp.Incomplete = d.bytes()
	}
	if stop == "refusal" {
		resp.Refusal = json.RawMessage(`{"type": "refusal"}`)
		if truthy(m.stopDetails) {
			resp.Refusal = json.RawMessage(m.stopDetails.Raw)
		}
	}
	read, written := m.usage["cache_read_input_tokens"], m.usage["cache_creation_input_tokens"]
	resp.Usage = Usage{InputTokens: m.usage["input_tokens"] + read + written, CachedTokens: read, CacheWriteTokens: written,
		OutputTokens: m.usage["output_tokens"]}

	raw := json.RawMessage(m.start.Raw)
	if !m.start.IsObject() {
		raw = json.RawMessage(`{}`)
	}
	raw = setRaw(raw, "model", jsonString(m.model))
	raw = setRaw(raw, "content", resp.Output)
	for _, f := range []struct {
		k string
		v gjson.Result
	}{{"stop_reason", m.stopReason}, {"stop_sequence", m.stopSequence}, {"stop_details", m.stopDetails},
		{"input_transformations", m.transforms}, {"container", m.container}, {"context_management", m.contextManage}} {
		if f.v.Exists() {
			raw = setRaw(raw, f.k, json.RawMessage(f.v.Raw))
		}
	}
	for _, k := range usageKeys {
		if v, ok := m.usage[k]; ok {
			raw = setRaw(raw, "usage."+k, jsonInt(v))
		}
	}
	resp.Raw = raw
	return resp
}

var usageKeys = []string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "output_tokens"}

func readUsage(dst map[string]int64, u gjson.Result, all bool) {
	for _, k := range usageKeys {
		if v := u.Get(k); v.Exists() && (all || v.Type != gjson.Null) {
			dst[k] = v.Int()
		}
	}
}

// anthropicReadStream assembles a streamed reply and reports Responses-style
// events to sink. An "error" event is a StreamFailure; a stream that ends without
// a stop reason is interrupted (often a thinking block without its signature).
func anthropicReadStream(sr *SSEReader, sink func(Event)) (*Response, error) {
	emit := func(kind, data string) {
		if sink != nil {
			sink(Event{Kind: kind, Data: json.RawMessage(data)})
		}
	}
	var (
		msg    *anthropicMessage
		blocks []*streamBlock
	)
	for {
		name, data, err := sr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if name == "ping" {
			continue
		}
		if !gjson.Valid(data) {
			var v any
			return nil, &unreadableError{json.Unmarshal([]byte(data), &v)}
		}
		ev := gjson.Parse(data)
		if name == "" {
			name = ev.Get("type").String()
		}
		if name == "error" {
			code := ev.Get("error.type").String()
			if code == "" {
				code = ErrorCode(data)
			}
			return nil, newStreamFailure(code, data)
		}
		if msg == nil && name != "message_start" {
			if oneOf(name, "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop") {
				return nil, streamInterrupted("the stream sent " + name + " before message_start")
			}
			continue
		}
		switch name {
		case "message_start":
			m := ev.Get("message")
			msg = &anthropicMessage{start: m, model: m.Get("model").String(), usage: map[string]int64{},
				stopReason: m.Get("stop_reason"), stopSequence: m.Get("stop_sequence"), stopDetails: m.Get("stop_details"),
				transforms: m.Get("input_transformations"), container: m.Get("container"),
				contextManage: m.Get("context_management")}
			readUsage(msg.usage, m.Get("usage"), true)
			blocks = nil
			for _, b := range m.Get("content").Array() {
				blocks = append(blocks, &streamBlock{start: b, kind: b.Get("type").String()})
			}
		case "content_block_start":
			cb := ev.Get("content_block")
			b := &streamBlock{start: cb, kind: cb.Get("type").String()}
			blocks = append(blocks, b)
			if b.kind == "thinking" {
				emit("response.reasoning_summary_part.added", "{}")
			}
			if b.kind == "fallback" {
				if m := cb.Get("to.model"); m.Type == gjson.String {
					msg.model = m.Str
				}
			}
		case "content_block_delta":
			i := int(ev.Get("index").Int())
			if i < 0 || i >= len(blocks) {
				return nil, streamInterrupted("the stream sent a delta for an unknown content block")
			}
			b, d := blocks[i], ev.Get("delta")
			switch d.Get("type").String() {
			case "text_delta":
				if b.kind == "text" {
					b.text.WriteString(d.Get("text").String())
					b.textDelta = true
				}
				emit("response.output_text.delta", `{"delta": `+string(jsonString(d.Get("text").String()))+`}`)
			case "thinking_delta":
				if b.kind == "thinking" {
					b.thinking.WriteString(d.Get("thinking").String())
					b.thinkDelta = true
				}
				emit("response.reasoning_summary_text.delta", `{"delta": `+string(jsonString(d.Get("thinking").String()))+`}`)
			case "signature_delta":
				if b.kind == "thinking" {
					sig := d.Get("signature").String()
					b.signature = &sig
				}
			case "input_json_delta":
				b.input = append(b.input, d.Get("partial_json").String()...)
			case "citations_delta":
				if b.kind == "text" {
					b.citations = append(b.citations, json.RawMessage(d.Get("citation").Raw))
				}
			case "compaction_delta":
				if b.kind == "compaction" {
					b.compaction = map[string]json.RawMessage{
						"content":           json.RawMessage(rawOrNull(d.Get("content"))),
						"encrypted_content": json.RawMessage(rawOrNull(d.Get("encrypted_content"))),
					}
				}
			}
		case "content_block_stop":
			i := int(ev.Get("index").Int())
			if i >= 0 && i < len(blocks) && blocks[i].kind == "thinking" {
				emit("response.reasoning_summary_part.done", "{}")
			} else {
				emit("response.output_item.done", "{}")
			}
		case "message_delta":
			d := ev.Get("delta")
			msg.stopReason, msg.stopSequence, msg.stopDetails = d.Get("stop_reason"), d.Get("stop_sequence"), d.Get("stop_details")
			if c := d.Get("container"); c.Exists() && c.Type != gjson.Null {
				msg.container = c
			}
			if c := ev.Get("context_management"); c.Exists() && c.Type != gjson.Null {
				msg.contextManage = c
			}
			if t := ev.Get("input_transformations"); t.Exists() && t.Type != gjson.Null {
				msg.transforms = t
			}
			readUsage(msg.usage, ev.Get("usage"), false)
		case "message_stop":
			emit("response.completed", "{}")
		}
	}
	if msg == nil || !truthy(msg.stopReason) {
		return nil, streamInterrupted("the stream ended before message_stop (no stop_reason)")
	}
	msg.blocks = make([]json.RawMessage, len(blocks))
	for i, b := range blocks {
		msg.blocks[i] = b.final()
	}
	return msg.response(), nil
}

// anthropicFromJSON reads a non-streamed reply, which must have a stop reason.
func anthropicFromJSON(data []byte) (*Response, error) {
	obj, err := checkJSONReply(data, func(d json.RawMessage) bool { return truthy(gjson.GetBytes(d, "stop_reason")) })
	if err != nil {
		return nil, err
	}
	m := gjson.ParseBytes(obj)
	msg := &anthropicMessage{start: m, model: m.Get("model").String(), usage: map[string]int64{},
		stopReason: m.Get("stop_reason"), stopSequence: m.Get("stop_sequence"), stopDetails: m.Get("stop_details"),
		transforms: m.Get("input_transformations"), container: m.Get("container"), contextManage: m.Get("context_management")}
	readUsage(msg.usage, m.Get("usage"), true)
	for _, b := range m.Get("content").Array() {
		msg.blocks = append(msg.blocks, cleanBlock(b))
	}
	return msg.response(), nil
}

// Digest implements Provider: the reply's content blocks become one assistant
// message (none when there are no blocks). A tool call cut off by max_tokens or a
// refusal is still listed; Response.Incomplete tells the caller not to run it.
func (p *AnthropicProvider) Digest(resp *Response, keepReasoning bool) ([]json.RawMessage, []ToolCall, string) {
	var (
		blocks []json.RawMessage
		calls  []ToolCall
		text   strings.Builder
	)
	for _, b := range gjson.ParseBytes(resp.Output).Array() {
		kind := b.Get("type").String()
		if !keepReasoning && (kind == "thinking" || kind == "redacted_thinking") {
			continue
		}
		blocks = append(blocks, cleanBlock(b))
		switch kind {
		case "text":
			text.WriteString(b.Get("text").String())
		case "tool_use":
			calls = append(calls, ToolCall{CallID: b.Get("id").String(), Name: b.Get("name").String(),
				Arguments: rawOrNull(b.Get("input"))})
		}
	}
	if len(blocks) == 0 {
		return nil, calls, text.String()
	}
	var o object
	o.set("role", jsonString("assistant"))
	o.set("content", rawArray(blocks))
	return []json.RawMessage{o.bytes()}, calls, text.String()
}
