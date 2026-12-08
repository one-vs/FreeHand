package provider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const testSession = "0123456789abcdef0123456789abcdef"

// rewritten are scenarios whose final transcript is not an append-only record of
// what was sent (the model or the harness rewrote it between calls), so request N
// cannot be rebuilt from a prefix of it: those requests are rebuilt from the items
// they carried, and their digests are not compared with the transcript.
var rewritten = map[string]string{
	"transcript_edit_responses":     "the model rewrites the first user message",
	"api_error_last_good_responses": "the edit is rolled back to last_good",
	"image_responses":               "the model appends an image item mid-turn, before the turn's own items",
	"compaction_responses":          "compaction replaces the history",
	"compaction_chat":               "compaction replaces the history",
	"compaction_anthropic":          "compaction replaces the history",
}

func formatOf(path string) (format, suffix string) {
	switch {
	case strings.HasSuffix(path, "/responses"):
		return Responses, "/responses"
	case strings.HasSuffix(path, "/chat/completions"):
		return Chat, "/chat/completions"
	case strings.HasSuffix(path, "/v1/messages?beta=true"):
		return Anthropic, "/v1/messages?beta=true"
	}
	return "", ""
}

// requestInputs recovers what a recorded request was built from: the config
// values it shows, the prompt, the tools (function-tool shape) and its item count.
func requestInputs(t *testing.T, format string, body []byte) (cfg map[string]any, prompt string, tools []json.RawMessage, items []json.RawMessage) {
	t.Helper()
	b := gjson.ParseBytes(body)
	cfg = map[string]any{"model": b.Get("model").String(), "stream": b.Get("stream").Bool()}
	switch format {
	case Responses:
		prompt = b.Get("instructions").String()
		for _, x := range b.Get("tools").Array() {
			tools = append(tools, json.RawMessage(x.Raw))
		}
		for _, x := range b.Get("input").Array() {
			items = append(items, json.RawMessage(x.Raw))
		}
		cfg["reasoning_effort"] = b.Get("reasoning.effort").String()
		if v := b.Get("max_output_tokens"); v.Exists() {
			cfg["max_output_tokens"] = v.Int()
		}
		if !b.Get("prompt_cache_key").Exists() {
			cfg["prompt_cache_key"] = false
		}
	case Chat:
		msgs := b.Get("messages").Array()
		prompt = msgs[0].Get("content").String()
		for _, m := range msgs[1:] {
			items = append(items, json.RawMessage(m.Raw))
		}
		for _, x := range b.Get("tools").Array() {
			fn := x.Get("function")
			spec := `{"type": "function"}`
			spec, _ = sjson.SetRaw(spec, "name", fn.Get("name").Raw)
			spec, _ = sjson.SetRaw(spec, "description", fn.Get("description").Raw)
			spec, _ = sjson.SetRaw(spec, "parameters", fn.Get("parameters").Raw)
			tools = append(tools, json.RawMessage(spec))
		}
		for _, k := range []string{"max_tokens", "max_completion_tokens"} {
			if v := b.Get(k); v.Exists() {
				cfg["max_output_tokens"] = v.Int()
			}
		}
	case Anthropic:
		prompt = b.Get("system").String()
		for _, m := range b.Get("messages").Array() {
			items = append(items, json.RawMessage(m.Raw))
		}
		for _, x := range b.Get("tools").Array() {
			spec := `{"type": "function"}`
			spec, _ = sjson.SetRaw(spec, "name", x.Get("name").Raw)
			spec, _ = sjson.SetRaw(spec, "description", x.Get("description").Raw)
			spec, _ = sjson.SetRaw(spec, "parameters", x.Get("input_schema").Raw)
			tools = append(tools, json.RawMessage(spec))
		}
		cfg["max_output_tokens"] = b.Get("max_tokens").Int()
		if e := b.Get("output_config.effort"); e.Exists() {
			cfg["reasoning_effort"] = e.String()
		} else if b.Get("thinking.type").String() == "disabled" {
			cfg["reasoning_effort"] = "none"
		}
		if b.Get("thinking.display").Exists() {
			cfg["reasoning_summary"] = "auto"
		}
		if b.Get("tool_choice.disable_parallel_tool_use").Bool() {
			cfg["parallel_tool_calls"] = false
		}
	}
	return
}

// newProvider: Anthropic requests of one scenario share a provider (its cache
// breakpoints follow the earlier requests).
func newProvider(format string, shared *Provider) Provider {
	if format != Anthropic {
		p, _ := New(format)
		return p
	}
	if *shared == nil {
		*shared = NewAnthropic()
	}
	return *shared
}

func TestGoldenHTTP(t *testing.T) {
	root, err := golden.Root()
	if err != nil {
		t.Fatal(err)
	}
	names, err := golden.Scenarios(root)
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, name := range names {
		sc, err := golden.Load(root, name)
		if err != nil {
			t.Fatal(err)
		}
		if len(sc.Exchanges) == 0 {
			continue
		}
		format, _ := formatOf(sc.Exchanges[0].Path)
		if format == "" {
			continue
		}
		ran++
		t.Run(name, func(t *testing.T) { runGolden(t, sc, format) })
	}
	if ran < 10 {
		t.Fatalf("only %d golden scenarios ran", ran)
	}
}

func runGolden(t *testing.T, sc *golden.Scenario, format string) {
	raw, err := sc.ReadJSON("session/transcript.json")
	if err != nil {
		t.Fatal(err)
	}
	final, err := transcript.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := sc.ReadJSON("session/log/journal.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var calls []gjson.Result
	for _, ln := range strings.Split(string(journal), "\n") {
		if r := gjson.Parse(ln); r.Get("kind").String() == "model_call" {
			calls = append(calls, r)
		}
	}
	_, rw := rewritten[sc.Name]
	ok := 0
	var shared Provider
	for _, ex := range sc.Exchanges {
		srv := golden.NewServer(t, ex.Reply)
		_, suffix := formatOf(ex.Path)
		prefix := strings.TrimSuffix(ex.Path, suffix)
		cfgMap, prompt, tools, sent := requestInputs(t, format, ex.Body)
		cfgMap["api_base"] = srv.URL + prefix
		cfgJSON, _ := json.Marshal(cfgMap)
		doc, err := config.ParseDoc(cfgJSON)
		if err != nil {
			t.Fatal(err)
		}
		items := sent
		k := len(sent)
		fromPrefix := !rw && k <= len(final)
		if fromPrefix {
			items = final[:k]
		}
		token := ""
		if a := ex.Headers["authorization"]; a != "" {
			token = "fake-key"
		}
		if a := ex.Headers["x-api-key"]; a != "" { // recorded as <KEY:last4>
			token = "fake-" + strings.TrimSuffix(strings.TrimPrefix(a, "<KEY:"), ">")
		}
		req := &Request{Items: items, Prompt: prompt, Tools: tools, Config: doc, SessionID: testSession,
			UserAgent: "freehand/0.1.3", Hooks: Hooks{
				Credentials: func(context.Context, bool) (Credentials, error) {
					return Credentials{Token: token, Kind: "api_key"}, nil
				},
			}}
		p := newProvider(format, &shared)
		if a, isA := p.(*AnthropicProvider); isA && rw {
			a.ResetCachePoints() // the harness replaced the history between these requests
		}
		var events []Event
		resp, callErr := p.Call(context.Background(), req, func(e Event) { events = append(events, e) })

		got := srv.Received()
		if len(got) != 1 {
			t.Fatalf("request %d: server got %d requests, want 1 (err %v)", ex.N, len(got), callErr)
		}
		masks := golden.Masks{}
		body, err := masks.Normalize(got[0].Body)
		if err != nil {
			t.Fatalf("request %d: body is not JSON: %v", ex.N, err)
		}
		if eq, d := golden.EqualOrdered(body, ex.Body); !eq {
			t.Errorf("request %d body differs (items from transcript prefix: %v): %s", ex.N, fromPrefix, d)
		}
		wantPath := ex.Path
		if format == Anthropic { // the replay server records the path only; the query is checked in anthropic_test.go
			wantPath, _, _ = strings.Cut(wantPath, "?")
		}
		if got[0].Path != wantPath {
			t.Errorf("request %d path %q, want %q", ex.N, got[0].Path, wantPath)
		}
		for h, want := range ex.Headers {
			v := got[0].Header.Get(h)
			switch {
			case h == "authorization":
				v = "Bearer " + golden.MaskKey(strings.TrimPrefix(v, "Bearer "))
			case h == "x-api-key":
				v = golden.MaskKey(v)
			case h == "user-agent" && format == Anthropic: // recorded from another client; this one names itself
				want = req.UserAgent
			}
			if v != want {
				t.Errorf("request %d header %s = %q, want %q", ex.N, h, v, want)
			}
		}

		if ex.Reply.Status != 200 {
			var me *ModelError
			if callErr == nil || !errors.As(callErr, &me) || me.Status != ex.Reply.Status {
				t.Errorf("request %d: want a ModelError with status %d, got %v", ex.N, ex.Reply.Status, callErr)
			}
			continue
		}
		if callErr != nil {
			t.Fatalf("request %d: %v", ex.N, callErr)
		}
		if len(events) == 0 {
			t.Errorf("request %d: no stream events", ex.N)
		}
		if ok < len(calls) {
			c := calls[ok]
			u := resp.Usage
			if u.InputTokens != c.Get("input_tokens").Int() || u.CachedTokens != c.Get("cached_tokens").Int() ||
				u.OutputTokens != c.Get("output_tokens").Int() || u.ReasoningTokens != c.Get("reasoning_tokens").Int() ||
				u.CacheWriteTokens != c.Get("cache_write_tokens").Int() || resp.Status != c.Get("status").String() {
				t.Errorf("request %d: usage %+v status %q, journal %s", ex.N, u, resp.Status, c.Raw)
			}
			if m := c.Get("model"); m.Type == gjson.String && resp.Model != m.Str {
				t.Errorf("request %d: model %q, journal %q", ex.N, resp.Model, m.Str)
			}
		}
		ok++
		if !fromPrefix {
			continue
		}
		digested, _, _ := p.Digest(resp, true)
		if k+len(digested) > len(final) {
			t.Fatalf("request %d: %d digested items run past the transcript (%d after %d)", ex.N, len(digested), len(final), k)
		}
		for i, it := range digested {
			norm, err := masks.Normalize(it)
			if err != nil {
				t.Fatal(err)
			}
			if eq, d := golden.EqualOrdered(norm, final[k+i]); !eq {
				t.Errorf("request %d: digested item %d != transcript item %d: %s\n got  %s\n want %s", ex.N, i, k+i, d,
					golden.Pretty(norm), golden.Pretty(final[k+i]))
			}
		}
	}
	if ok != len(calls) {
		t.Errorf("%d successful calls, journal has %d model_call records", ok, len(calls))
	}
}
